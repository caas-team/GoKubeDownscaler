package kubernetes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	keda "github.com/kedacore/keda/v2/pkg/generated/clientset/versioned"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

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
