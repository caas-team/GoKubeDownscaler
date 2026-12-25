package kubernetes

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	jsonpatch "github.com/evanphx/json-patch/v5"
	keda "github.com/kedacore/keda/v2/pkg/generated/clientset/versioned"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubernetesclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// TestApplyPendingServerSidePatch covers apply, cleanup, dry-run, and failure handling.
func TestApplyPendingServerSidePatch(t *testing.T) {
	t.Parallel()

	const pending = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo","namespace":"default"},"spec":{"replicas":0}}`
	const annotation = "downscaler/need-field-management"
	tests := []struct {
		name        string
		annotated   bool
		alreadyOwns bool
		dryRun      bool
		failRequest int
		requests    int
		wantError   bool
	}{
		{name: "applies then removes annotation", annotated: true, requests: 2},
		{name: "existing ownership does not hide a new pending patch", annotated: true, alreadyOwns: true, requests: 2},
		{name: "no pending patch", requests: 0},
		{name: "dry run leaves pending patch", annotated: true, dryRun: true, requests: 0},
		{name: "apply failure leaves annotation", annotated: true, failRequest: 1, requests: 1, wantError: true},
		{name: "cleanup failure is returned", annotated: true, failRequest: 2, requests: 2, wantError: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			type capturedRequest struct {
				contentType string
				manager     string
				force       string
				body        []byte
			}
			var requests []capturedRequest
			var requestsMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodPatch, request.Method)
				assert.Equal(t, "/apis/apps/v1/namespaces/default/deployments/demo", request.URL.Path)
				body, err := io.ReadAll(request.Body)
				assert.NoError(t, err)

				requestsMu.Lock()

				requests = append(requests, capturedRequest{
					contentType: request.Header.Get("Content-Type"),
					manager:     request.URL.Query().Get("fieldManager"),
					force:       request.URL.Query().Get("force"),
					body:        body,
				})
				requestCount := len(requests)
				requestsMu.Unlock()
				writer.Header().Set("Content-Type", "application/json")

				if requestCount == testCase.failRequest {
					http.Error(writer, "patch failed", http.StatusInternalServerError)
					return
				}

				_, err = writer.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo","namespace":"default"}}`))
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			kubeClient, err := kubernetesclient.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)

			testClient := client{clientsets: &scalable.Clientsets{Kubernetes: kubeClient}, dryRun: testCase.dryRun}

			deployment := appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", ResourceVersion: "123"},
			}
			if testCase.annotated {
				deployment.Annotations = map[string]string{annotation: pending}
			}

			if testCase.alreadyOwns {
				deployment.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "gokubedownscaler", Operation: metav1.ManagedFieldsOperationApply}}
			}

			raw, err := json.Marshal(deployment)
			require.NoError(t, err)
			workload, err := scalable.ParseWorkloadFromRawObject("deployment", raw)
			require.NoError(t, err)

			if testCase.annotated {
				_, err = testClient.DownscaleWorkload(values.AbsoluteReplicas(0), workload, true, t.Context(), nil)
				require.ErrorIs(t, err, ErrServerSidePatchPending)
			}

			err = testClient.ApplyPendingServerSidePatch(workload, nil, t.Context())
			if testCase.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			requestsMu.Lock()

			recorded := append([]capturedRequest(nil), requests...)
			requestsMu.Unlock()
			require.Len(t, recorded, testCase.requests)

			if len(recorded) == 0 {
				return
			}

			assert.Equal(t, "application/apply-patch+yaml", recorded[0].contentType)
			assert.Equal(t, "gokubedownscaler", recorded[0].manager)
			assert.Equal(t, "true", recorded[0].force)
			assert.JSONEq(t, `{
				"apiVersion":"apps/v1","kind":"Deployment",
				"metadata":{"name":"demo","namespace":"default","resourceVersion":"123"},"spec":{"replicas":0}
			}`, string(recorded[0].body))

			if len(recorded) < 2 {
				return
			}

			assert.Equal(t, "application/json-patch+json", recorded[1].contentType)
			patch, err := jsonpatch.DecodePatch(recorded[1].body)
			require.NoError(t, err)
			cleaned, err := patch.Apply(raw)
			require.NoError(t, err)
			var cleanedDeployment appsv1.Deployment
			require.NoError(t, json.Unmarshal(cleaned, &cleanedDeployment))
			assert.NotContains(t, cleanedDeployment.Annotations, annotation)

			// A cleanup based on an older value must not remove a newer pending patch.
			deployment.Annotations[annotation] = `{"new":"patch"}`
			updated, err := json.Marshal(deployment)
			require.NoError(t, err)
			_, err = patch.Apply(updated)
			assert.Error(t, err, "cleanup must not remove a newer pending patch")
		})
	}
}

// TestDownscaleScaledObjectServerSidePatch checks the request sent to KEDA for a direct downscale.
func TestDownscaleScaledObjectServerSidePatch(t *testing.T) {
	t.Parallel()

	requestBodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, http.MethodPatch, request.Method)
		assert.Equal(t, "/apis/keda.sh/v1alpha1/namespaces/default/scaledobjects/demo", request.URL.Path)
		assert.Equal(t, "application/apply-patch+yaml", request.Header.Get("Content-Type"))
		assert.Equal(t, "gokubedownscaler", request.URL.Query().Get("fieldManager"))
		assert.Equal(t, "true", request.URL.Query().Get("force"))
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)

		requestBodies <- body

		writer.Header().Set("Content-Type", "application/json")
		_, err = writer.Write([]byte(`{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject"}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	kedaClient, err := keda.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	testClient := client{clientsets: &scalable.Clientsets{Keda: kedaClient}}
	workload, err := scalable.ParseWorkloadFromRawObject("scaledobject", []byte(`{
		"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject",
		"metadata":{"name":"demo","namespace":"default"},
		"spec":{"scaleTargetRef":{"name":"demo"},"triggers":[{"type":"cpu","metadata":{"value":"50"}}]}
	}`))
	require.NoError(t, err)

	_, err = testClient.DownscaleWorkload(values.AbsoluteReplicas(0), workload, true, t.Context(), nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject",
		"metadata":{"name":"demo","namespace":"default","annotations":{
			"autoscaling.keda.sh/paused-replicas":"0","downscaler/original-replicas":"-1"
		}}
	}`, string(<-requestBodies))
}

func TestClient_GetScaledObjects(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/apis/keda.sh/v1alpha1/namespaces/team-a/scaledobjects", request.URL.Path)
		writer.Header().Set("Content-Type", "application/json")

		_, err := writer.Write([]byte(`{
			"apiVersion": "keda.sh/v1alpha1",
			"kind": "ScaledObjectList",
			"items": [{
				"metadata": {"name": "test-scaledobject", "namespace": "team-a"},
				"spec": {"scaleTargetRef": {"name": "test-deploy"}}
			}]
		}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	kedaClient, err := keda.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	testClient := client{clientsets: &scalable.Clientsets{Keda: kedaClient}}

	scaledObjects, err := testClient.GetScaledObjects("team-a", t.Context())
	require.NoError(t, err)
	require.Len(t, scaledObjects, 1)
	assert.Equal(t, "test-scaledobject", scaledObjects[0].GetName())

	deployment, err := scalable.ParseWorkloadFromRawObject("deployment", []byte(`{
		"apiVersion": "apps/v1",
		"kind": "Deployment",
		"metadata": {"name": "test-deploy", "namespace": "team-a"}
	}`))
	require.NoError(t, err)
	assert.True(t, scalable.IsWorkloadExternallyManaged(deployment, scaledObjects))
}
