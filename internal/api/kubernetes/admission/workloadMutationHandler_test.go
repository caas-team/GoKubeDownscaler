package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/caas-team/gokubedownscaler/api/v1alpha1"
	client "github.com/caas-team/gokubedownscaler/internal/api/kubernetes"
	"github.com/caas-team/gokubedownscaler/internal/pkg/policy"
	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

type MockClient struct {
	client.Client
	mock.Mock
}

func (m *MockClient) GetNamespaceScope(
	namespace string,
	ctx context.Context,
) (*values.NamespaceScope, error) {
	args := m.Called(namespace, ctx)
	return args.Get(0).(*values.NamespaceScope), args.Error(1)
}

// namespaceScope wraps a scope into a namespace scope without labels.
func namespaceScope(scope *values.Scope) *values.NamespaceScope {
	return &values.NamespaceScope{Scope: scope}
}

func (m *MockClient) GetDownscalePolicies(namespaces []string, ctx context.Context) ([]*policy.Policy, error) {
	args := m.Called(namespaces, ctx)
	return args.Get(0).([]*policy.Policy), args.Error(1)
}

// newDownscalePolicy returns a parsed DownscalePolicy that applies to the whole namespace.
func newDownscalePolicy(t *testing.T, namespace string, policyValues *v1alpha1.DownscalePolicyValues) *policy.Policy {
	t.Helper()

	object := &v1alpha1.DownscalePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Spec:       v1alpha1.DownscalePolicySpec{DownscalePolicyValues: *policyValues},
	}

	scope := values.NewScope()
	err := scope.GetScopeFromAnnotations(values.PolicyValuesToAnnotations(policyValues), noopResourceLogger{}, nil, t.Context())
	require.NoError(t, err)

	return policy.New(object, scope, nil)
}

type noopResourceLogger struct{}

func (noopResourceLogger) ErrorInvalidAnnotation(string, string, context.Context) {}

func (noopResourceLogger) ErrorIncompatibleFields(string, context.Context) {}

func (m *MockClient) GetScaledObjects(namespace string, ctx context.Context) ([]scalable.Workload, error) {
	args := m.Called(namespace, ctx)
	return args.Get(0).([]scalable.Workload), args.Error(1)
}

func newDeploymentAdmissionRequest(t *testing.T, uid, namespace string, rawJSON []byte) *http.Request {
	t.Helper()

	admissionReview := admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			UID:       types.UID(uid),
			Kind:      metav1.GroupVersionKind{Kind: "Deployment"},
			Namespace: namespace,
			Object: k8sruntime.RawExtension{
				Raw: rawJSON,
			},
		},
	}
	body, err := json.Marshal(admissionReview)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodPost, "/validate-workloads", bytes.NewBuffer(body))
	request.Header.Set("Content-Type", "application/json")

	return request
}

func newDeploymentRequestWithoutLabels(t *testing.T, namespace string) *http.Request {
	t.Helper()

	return newDeploymentAdmissionRequest(t, "valid-uid", namespace, []byte(`{
		"apiVersion":"apps/v1",
		"kind":"Deployment",
		"metadata":{
			"name":"test-deploy",
			"namespace":"`+namespace+`"
		},
		"spec":{
			"replicas":1,
			"selector":{"matchLabels":{"app":"demo"}},
			"template":{
				"metadata":{"labels":{"app":"demo"}},
				"spec":{"containers":[{"name":"nginx","image":"nginx:1.21"}]}
			}
		}
	}`))
}

func newDeploymentRequestWithLabels(t *testing.T, namespace string) *http.Request {
	t.Helper()

	return newDeploymentAdmissionRequest(t, "valid-uid", namespace, []byte(`{
		"apiVersion":"apps/v1",
		"kind":"Deployment",
		"metadata":{
			"name":"test-deploy",
			"namespace":"`+namespace+`",
			"labels": {"app":"demo"}
		},
		"spec":{
			"replicas":1,
			"selector":{"matchLabels":{"app":"demo"}},
			"template":{
				"metadata":{"labels":{"app":"demo"}},
				"spec":{"containers":[{"name":"nginx","image":"nginx:1.21"}]}
			}
		}
	}`))
}

func newDeploymentRequestWithExcludeAnnotationTrue(t *testing.T, namespace string) *http.Request {
	t.Helper()

	return newDeploymentAdmissionRequest(t, "valid-uid", namespace, []byte(`{
		"apiVersion":"apps/v1",
		"kind":"Deployment",
		"metadata":{
			"name":"test-deploy",
			"namespace":"`+namespace+`",
			"annotations":{"downscaler/exclude":"true"},
			"labels": {"app":"demo"}
		},
		"spec":{
			"replicas":1,
			"selector":{"matchLabels":{"app":"demo"}},
			"template":{
				"metadata":{"labels":{"app":"demo"}},
				"spec":{"containers":[{"name":"nginx","image":"nginx:1.21"}]}
			}
		}
	}`))
}

// buildScaledObjectFromBytes returns a scalable.Workload from raw JSON bytes for tests.
func buildScaledObjectFromBytes(t *testing.T, namespace string) scalable.Workload {
	t.Helper()

	rawSo := []byte(`{
		"apiVersion": "keda.sh/v1alpha1",
		"kind": "ScaledObject",
		"metadata": {
			"name": "test-deploy",
			"namespace": "` + namespace + `"
		},
		"spec": {
			"scaleTargetRef": {
				"name": "test-deploy",
				"kind": "Deployment",
				"apiVersion": "apps/v1"
			},
			"minReplicaCount": 1,
			"maxReplicaCount": 5
		}
	}`)

	soWorkload, err := scalable.ParseWorkloadFromRawObject("scaledobject", rawSo)
	if err != nil {
		t.Fatalf("failed to parse scaledobject from bytes: %v", err)
	}

	return soWorkload
}

func newHandlerWithMocks(mockClient *MockClient) *WorkloadMutationHandler {
	return NewWorkloadMutationHandler(
		mockClient,
		values.NewScope(), values.NewScope(), values.GetDefaultScope(),
		false, nil, &util.RegexList{regexp.MustCompile(".*")}, &util.ExcludeNamespaceFilter{}, &util.ExcludeWorkloadFilter{},
		map[string]struct{}{"deployments": {}, "scaledobjects": {}}, false, false,
		nil, false, nil,
	)
}

// TestMutationPendingServerSidePatch covers the webhook's pending-patch lifecycle and no-op paths.
func TestMutationPendingServerSidePatch(t *testing.T) {
	t.Parallel()

	const pendingAnnotation = "downscaler/need-field-management"
	const originalAnnotation = "downscaler/original-replicas"

	mutate := func(t *testing.T, raw []byte, serverSide, dryRun bool) []byte {
		t.Helper()

		workload, err := scalable.ParseWorkloadFromRawObject("deployment", raw)
		require.NoError(t, err)

		review := &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{UID: "test"}}
		response, err := mutateWorkload(workload, review, values.AbsoluteReplicas(0), dryRun, false, serverSide, nil)
		require.NoError(t, err)
		require.True(t, response.Response.Allowed)
		require.Equal(t, types.UID("test"), response.Response.UID)

		if len(response.Response.Patch) == 0 {
			return raw
		}

		require.Equal(t, admissionv1.PatchTypeJSONPatch, *response.Response.PatchType)
		patch, err := jsonpatch.DecodePatch(response.Response.Patch)
		require.NoError(t, err)
		result, err := patch.Apply(raw)
		require.NoError(t, err)

		return result
	}

	initial := []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo","namespace":"default"},"spec":{"replicas":3}}`)

	t.Run("mutation stores an applicable patch and preserves it on reinvocation", func(t *testing.T) {
		t.Parallel()

		mutated := mutate(t, initial, true, false)
		var deployment appsv1.Deployment
		require.NoError(t, json.Unmarshal(mutated, &deployment))
		require.EqualValues(t, 0, *deployment.Spec.Replicas)
		require.Equal(t, "3", deployment.Annotations[originalAnnotation])
		pending := deployment.Annotations[pendingAnnotation]
		require.NotEmpty(t, pending)
		assert.JSONEq(t, `{
			"apiVersion":"apps/v1","kind":"Deployment",
			"metadata":{"name":"demo","namespace":"default","annotations":{"downscaler/original-replicas":"3"}},
			"spec":{"replicas":0}
		}`, pending)

		// Reinvocation must not replace the patch before the downscaler applies it.
		reinvoked := mutate(t, mutated, true, false)
		require.NoError(t, json.Unmarshal(reinvoked, &deployment))
		assert.Equal(t, pending, deployment.Annotations[pendingAnnotation])

		*deployment.Spec.Replicas = 5
		updated, err := json.Marshal(deployment)
		require.NoError(t, err)
		updated = mutate(t, updated, true, false)
		require.NoError(t, json.Unmarshal(updated, &deployment))
		assert.EqualValues(t, 0, *deployment.Spec.Replicas)
		assert.Equal(t, "5", deployment.Annotations[originalAnnotation])
		const expectedUpdatedPatch = `{
			"apiVersion":"apps/v1","kind":"Deployment",
			"metadata":{"name":"demo","namespace":"default","annotations":{"downscaler/original-replicas":"5"}},
			"spec":{"replicas":0}
		}`
		assert.JSONEq(t, expectedUpdatedPatch, deployment.Annotations[pendingAnnotation])

		// A later apply must retain the saved replicas even if the manager already owns fields.
		delete(deployment.Annotations, pendingAnnotation)
		deployment.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "gokubedownscaler", Operation: metav1.ManagedFieldsOperationApply}}
		*deployment.Spec.Replicas = 5
		updated, err = json.Marshal(deployment)
		require.NoError(t, err)
		updated = mutate(t, updated, true, false)
		require.NoError(t, json.Unmarshal(updated, &deployment))
		assert.JSONEq(t, expectedUpdatedPatch, deployment.Annotations[pendingAnnotation])
	})

	tests := []struct {
		name         string
		raw          []byte
		serverSide   bool
		dryRun       bool
		wantReplicas int32
		unchanged    bool
	}{
		{
			name: "already at target without annotations",
			raw: []byte(`{
				"apiVersion":"apps/v1","kind":"Deployment",
				"metadata":{"name":"demo","namespace":"default"},"spec":{"replicas":0}
			}`),
			serverSide:   true,
			wantReplicas: 0,
			unchanged:    true,
		},
		{name: "field management disabled", raw: initial, wantReplicas: 0},
		{name: "dry run", raw: initial, serverSide: true, dryRun: true, wantReplicas: 3, unchanged: true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mutated := mutate(t, testCase.raw, testCase.serverSide, testCase.dryRun)
			if testCase.unchanged {
				assert.JSONEq(t, string(testCase.raw), string(mutated))
			}
			var deployment appsv1.Deployment
			require.NoError(t, json.Unmarshal(mutated, &deployment))
			require.NotNil(t, deployment.Spec.Replicas)
			assert.Equal(t, testCase.wantReplicas, *deployment.Spec.Replicas)
			assert.NotContains(t, deployment.Annotations, pendingAnnotation)
		})
	}
}

// TestScaledObjectMutationPendingPatch checks that the webhook stores an apply object, not JSON Patch operations.
func TestScaledObjectMutationPendingPatch(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject",
		"metadata":{"name":"demo","namespace":"default"},
		"spec":{"scaleTargetRef":{"name":"demo"},"triggers":[{"type":"cpu","metadata":{"value":"50"}}]}
	}`)
	workload, err := scalable.ParseWorkloadFromRawObject("scaledobject", raw)
	require.NoError(t, err)

	review := &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{UID: "test"}}
	response, err := mutateWorkload(workload, review, values.AbsoluteReplicas(0), false, false, true, nil)
	require.NoError(t, err)
	require.True(t, response.Response.Allowed)
	require.NotNil(t, response.Response.PatchType)
	require.Equal(t, admissionv1.PatchTypeJSONPatch, *response.Response.PatchType)
	patch, err := jsonpatch.DecodePatch(response.Response.Patch)
	require.NoError(t, err)
	mutated, err := patch.Apply(raw)
	require.NoError(t, err)
	var object metav1.PartialObjectMetadata
	require.NoError(t, json.Unmarshal(mutated, &object))
	assert.Equal(t, "0", object.Annotations["autoscaling.keda.sh/paused-replicas"])
	assert.Equal(t, "-1", object.Annotations["downscaler/original-replicas"])
	assert.JSONEq(t, `{
		"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject",
		"metadata":{"name":"demo","namespace":"default","annotations":{
			"autoscaling.keda.sh/paused-replicas":"0","downscaler/original-replicas":"-1"
		}}
	}`, object.Annotations["downscaler/need-field-management"])
}

// TestHandleWorkloadMutationReturnsPendingPatch checks the complete admission response and its JSON patch.
func TestHandleWorkloadMutationReturnsPendingPatch(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"apiVersion":"apps/v1","kind":"Deployment",
		"metadata":{"name":"demo","namespace":"default","labels":{"app":"demo"}},"spec":{"replicas":3}
	}`)
	scope := values.NewScope()
	scope.DownscaleReplicas = values.AbsoluteReplicas(0)
	require.NoError(t, scope.ForceDowntime.Set("always"))

	mockClient := &MockClient{}
	mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil).Once()
	handler := newHandlerWithMocks(mockClient)
	handler.includeResourcesSet = map[string]struct{}{"deployments": {}}
	handler.serverSidePatching = true

	recorder := httptest.NewRecorder()
	handler.HandleWorkloadMutation(t.Context(), recorder, newDeploymentAdmissionRequest(t, "request-id", "default", raw))
	require.Equal(t, http.StatusOK, recorder.Code)
	var review admissionv1.AdmissionReview
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &review))
	require.NotNil(t, review.Response)
	require.True(t, review.Response.Allowed)
	require.Equal(t, types.UID("request-id"), review.Response.UID)
	require.NotNil(t, review.Response.PatchType)
	require.Equal(t, admissionv1.PatchTypeJSONPatch, *review.Response.PatchType)
	patch, err := jsonpatch.DecodePatch(review.Response.Patch)
	require.NoError(t, err)
	mutated, err := patch.Apply(raw)
	require.NoError(t, err)
	var deployment appsv1.Deployment
	require.NoError(t, json.Unmarshal(mutated, &deployment))
	require.EqualValues(t, 0, *deployment.Spec.Replicas)
	require.NotEmpty(t, deployment.Annotations["downscaler/need-field-management"])
	mockClient.AssertExpectations(t)
}

//nolint:dupl // duplication could be improved later
func TestEvaluateMutation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		setupMocks      func(*testing.T, *MockClient)
		setupHandler    func(*WorkloadMutationHandler)
		request         func(*testing.T) *http.Request
		expectedMessage string
		expectedCode    int32
	}{
		{
			name: "Workload excluded because uptime",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()

				scope := values.NewScope()
				scope.DownscaleReplicas = values.AbsoluteReplicas(0)
				_ = scope.ForceUptime.Set("always")

				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"}; h.dryRun = true },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload matches scaling up conditions",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload mutated because downtime",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()

				scope := values.NewScope()
				scope.DownscaleReplicas = values.AbsoluteReplicas(0)
				_ = scope.ForceDowntime.Set("always")

				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"}; h.dryRun = true },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "would have patched",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload mutated because of downscale policy",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()

				downscalePolicy := newDownscalePolicy(t, "default", &v1alpha1.DownscalePolicyValues{ForceDowntime: "true"})

				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(values.NewScope()), nil)
				mockClient.On("GetDownscalePolicies", []string{"default"}, mock.Anything).Return([]*policy.Policy{downscalePolicy}, nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) {
				h.includeNamespaces = &[]string{"default"}
				h.dryRun = true
				h.downscalePolicy = true
			},
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "would have patched",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by downscale policy",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()

				downscalePolicy := newDownscalePolicy(t, "default", &v1alpha1.DownscalePolicyValues{Exclude: "true"})

				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(values.NewScope()), nil)
				mockClient.On("GetDownscalePolicies", []string{"default"}, mock.Anything).Return([]*policy.Policy{downscalePolicy}, nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) {
				h.includeNamespaces = &[]string{"default"}
				h.downscalePolicy = true
			},
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by annotation",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()
				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)

				scope := values.GetDefaultScope()
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"} },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithExcludeAnnotationTrue(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by namespace scope",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()

				scope := values.GetDefaultScope()
				_ = scope.Exclude.Set("true")

				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"} },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by exclude list",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()
				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) {
				h.includeNamespaces = &[]string{"default"}
				h.excludeWorkloads = &util.ExcludeWorkloadFilter{Workloads: util.RegexList{regexp.MustCompile("test-deploy")}}
			},
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by external scaling (keda)",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()
				scaledObject := buildScaledObjectFromBytes(t, "default") // uses subtest t
				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{scaledObject}, nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"} },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling, externally managed",
			expectedCode:    http.StatusAccepted,
		},
		{
			name:         "Workload ignored because namespace not included",
			setupMocks:   func(t *testing.T, mockClient *MockClient) { t.Helper() },
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"other-namespace"} },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "not in the list of included namespaces",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded because missing labels",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()
				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)

				scope := values.GetDefaultScope()
				mockClient.On("GetNamespaceScope", "default", mock.Anything).Return(namespaceScope(scope), nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) { h.includeNamespaces = &[]string{"default"} },
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithoutLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
		{
			name: "Workload excluded by exclude list (explicit workload)",
			setupMocks: func(t *testing.T, mockClient *MockClient) {
				t.Helper()
				mockClient.On("GetScaledObjects", "default", mock.Anything).Return([]scalable.Workload{}, nil)
			},
			setupHandler: func(h *WorkloadMutationHandler) {
				h.includeNamespaces = &[]string{"default"}
				excluded := util.ExcludeWorkloadFilter{Workloads: util.RegexList{regexp.MustCompile("test-deploy")}}
				h.excludeWorkloads = &excluded
			},
			request: func(t *testing.T) *http.Request {
				t.Helper()
				return newDeploymentRequestWithLabels(t, "default")
			},
			expectedMessage: "workload is excluded from downscaling",
			expectedCode:    http.StatusAccepted,
		},
	}

	for _, testCase := range tests {
		currentTest := testCase

		t.Run(currentTest.name, func(t *testing.T) {
			t.Parallel()

			mockClient := &MockClient{}
			handler := newHandlerWithMocks(mockClient)

			if currentTest.setupMocks != nil {
				currentTest.setupMocks(t, mockClient)
			}

			if currentTest.setupHandler != nil {
				currentTest.setupHandler(handler)
			}

			req := currentTest.request(t)
			input, _ := parseAdmissionReviewFromRequest(req)
			workload, _ := scalable.ParseWorkloadFromRawObject("deployment", input.Request.Object.Raw)

			resp, err := handler.evaluateWorkloadMutation(context.Background(), workload, input, false, slog.Default())
			require.NoError(t, err)
			require.Equal(t, currentTest.expectedCode, resp.Response.Result.Code)
			require.Contains(t, resp.Response.Result.Message, currentTest.expectedMessage)
		})
	}
}

func TestEvaluateMutation_DisableWorkloadScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		filter          func(t *testing.T) *util.WorkloadScopeFilter
		namespaceLabels map[string]string
		expectedMessage string
	}{
		{
			name:            "workload annotation applies when the filter is unset",
			filter:          func(*testing.T) *util.WorkloadScopeFilter { return nil },
			namespaceLabels: map[string]string{},
			expectedMessage: "workload is excluded from downscaling",
		},
		{
			name: "workload annotation ignored when the namespace name matches",
			filter: func(*testing.T) *util.WorkloadScopeFilter {
				return &util.WorkloadScopeFilter{Namespaces: util.RegexList{regexp.MustCompile("^team-a$")}}
			},
			namespaceLabels: map[string]string{},
			expectedMessage: "would have patched",
		},
		{
			name: "workload annotation ignored when the namespace labels match",
			filter: func(t *testing.T) *util.WorkloadScopeFilter {
				t.Helper()

				filter := &util.WorkloadScopeFilter{}
				require.NoError(t, filter.NamespaceSelector.Set("downscaler/workload-scope!=enabled"))

				return filter
			},
			namespaceLabels: map[string]string{"team": "a"},
			expectedMessage: "would have patched",
		},
		{
			name: "workload annotation applies when neither the name nor the labels match",
			filter: func(t *testing.T) *util.WorkloadScopeFilter {
				t.Helper()

				filter := &util.WorkloadScopeFilter{Namespaces: util.RegexList{regexp.MustCompile("^other$")}}
				require.NoError(t, filter.NamespaceSelector.Set("downscaler/workload-scope!=enabled"))

				return filter
			},
			namespaceLabels: map[string]string{"downscaler/workload-scope": "enabled"},
			expectedMessage: "workload is excluded from downscaling",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			scope := values.NewScope()
			scope.DownscaleReplicas = values.AbsoluteReplicas(0)
			require.NoError(t, scope.ForceDowntime.Set("always"))

			mockClient := &MockClient{}
			mockClient.On("GetScaledObjects", "team-a", mock.Anything).Return([]scalable.Workload{}, nil)
			mockClient.On("GetNamespaceScope", "team-a", mock.Anything).Return(
				&values.NamespaceScope{Scope: scope, Labels: testCase.namespaceLabels}, nil,
			)

			handler := newHandlerWithMocks(mockClient)
			handler.includeNamespaces = &[]string{"team-a"}
			handler.dryRun = true
			handler.disableWorkloadScope = testCase.filter(t)

			input, err := parseAdmissionReviewFromRequest(newDeploymentRequestWithExcludeAnnotationTrue(t, "team-a"))
			require.NoError(t, err)

			workload, err := scalable.ParseWorkloadFromRawObject("deployment", input.Request.Object.Raw)
			require.NoError(t, err)

			resp, err := handler.evaluateWorkloadMutation(t.Context(), workload, input, false, slog.Default())
			require.NoError(t, err)
			require.Equal(t, int32(http.StatusAccepted), resp.Response.Result.Code)
			require.Contains(t, resp.Response.Result.Message, testCase.expectedMessage)
		})
	}
}

func TestEvaluateMutationExcludeNamespaceSelector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		selector        string
		namespaceLabels map[string]string
		expectExcluded  bool
	}{
		{
			name:            "namespace excluded when its labels match the selector",
			selector:        "team=a",
			namespaceLabels: map[string]string{"team": "a"},
			expectExcluded:  true,
		},
		{
			name:            "namespace not excluded when its labels do not match the selector",
			selector:        "team=a",
			namespaceLabels: map[string]string{"team": "b"},
			expectExcluded:  false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mockClient := &MockClient{}
			mockClient.On("GetScaledObjects", "team-a", mock.Anything).Return([]scalable.Workload{}, nil)
			mockClient.On("GetNamespaceScope", "team-a", mock.Anything).Return(
				&values.NamespaceScope{Scope: values.NewScope(), Labels: testCase.namespaceLabels}, nil,
			)

			handler := newHandlerWithMocks(mockClient)
			handler.dryRun = true
			require.NoError(t, handler.excludeNamespaces.NamespaceSelector.Set(testCase.selector))

			input, err := parseAdmissionReviewFromRequest(newDeploymentRequestWithLabels(t, "team-a"))
			require.NoError(t, err)

			resp, err := handler.evaluateWorkloadMutation(t.Context(), mustParseDeployment(t, input), input, false, slog.Default())
			require.NoError(t, err)

			if testCase.expectExcluded {
				require.Contains(t, resp.Response.Result.Message, "workload is excluded from downscaling, doesn't need mutation")
			} else {
				require.NotContains(t, resp.Response.Result.Message, "excluded from downscaling")
			}

			mockClient.AssertCalled(t, "GetNamespaceScope", "team-a", mock.Anything)
		})
	}
}

func TestEvaluateMutationScaledObjectsLookupFails(t *testing.T) {
	t.Parallel()

	mockClient := &MockClient{}
	mockClient.On("GetScaledObjects", "team-a", mock.Anything).Return([]scalable.Workload{}, assert.AnError)

	handler := newHandlerWithMocks(mockClient)

	input, err := parseAdmissionReviewFromRequest(newDeploymentRequestWithLabels(t, "team-a"))
	require.NoError(t, err)

	resp, err := handler.evaluateWorkloadMutation(t.Context(), mustParseDeployment(t, input), input, false, slog.Default())
	require.ErrorIs(t, err, assert.AnError)
	require.True(t, resp.Response.Allowed)
	require.Empty(t, resp.Response.Patch)
	require.Contains(t, resp.Response.Result.Message, "failed to get scaledobjects from namespace")
}

func mustParseDeployment(t *testing.T, input *admissionv1.AdmissionReview) scalable.Workload {
	t.Helper()

	workload, err := scalable.ParseWorkloadFromRawObject("deployment", input.Request.Object.Raw)
	require.NoError(t, err)

	return workload
}
