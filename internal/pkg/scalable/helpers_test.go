package scalable

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func boolAsPointer(value bool) *bool {
	return &value
}

func int32Ptr(value int32) *int32 { return &value }

// assertBoolPointerEqual checks if two bool pointers equal in state, being nil or pointing to true or false.
func assertBoolPointerEqual(t *testing.T, expected, actual *bool) {
	t.Helper()

	if expected == nil {
		assert.Nil(t, actual)
		return
	}

	if assert.NotNil(t, actual) {
		assert.Equal(t, *expected, *actual)
	}
}

// fakeUnstructuredClient holds a single object. Like the API server, it only returns the object for its
// own kind, namespace and name. Its other methods panic, since the embedded client is nil.
type fakeUnstructuredClient struct {
	ctrlclient.Client
	object  *unstructured.Unstructured
	listErr error
	updated *unstructured.Unstructured
}

func (f *fakeUnstructuredClient) List(_ context.Context, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
	if f.listErr != nil {
		return f.listErr
	}

	wantGVK := f.object.GroupVersionKind()
	wantGVK.Kind += "List"

	gotGVK := list.GetObjectKind().GroupVersionKind()
	if gotGVK != wantGVK {
		return &apimeta.NoKindMatchError{GroupKind: gotGVK.GroupKind(), SearchedVersions: []string{gotGVK.Version}}
	}

	var options ctrlclient.ListOptions

	options.ApplyOptions(opts)

	if options.Namespace != "" && options.Namespace != f.object.GetNamespace() {
		return nil
	}

	list.(*unstructured.UnstructuredList).Items = []unstructured.Unstructured{*f.object.DeepCopy()}

	return nil
}

func (f *fakeUnstructuredClient) Get(
	_ context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object, _ ...ctrlclient.GetOption,
) error {
	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk != f.object.GroupVersionKind() || key != ctrlclient.ObjectKeyFromObject(f.object) {
		return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.String())
	}

	f.object.DeepCopyInto(obj.(*unstructured.Unstructured))

	return nil
}

func (f *fakeUnstructuredClient) Update(_ context.Context, obj ctrlclient.Object, _ ...ctrlclient.UpdateOption) error {
	f.updated = obj.(*unstructured.Unstructured)

	return nil
}

// newTestStatefulSetClientsets returns clientsets whose Kubernetes client lists the given
// StatefulSets of the default namespace, or fails with the given status if it isn't 200.
func newTestStatefulSetClientsets(t *testing.T, status int, statefulSets ...appsv1.StatefulSet) *Clientsets {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/apis/apps/v1/namespaces/default/statefulsets", request.URL.Path)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		assert.NoError(t, json.NewEncoder(writer).Encode(appsv1.StatefulSetList{
			TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSetList"},
			Items:    statefulSets,
		}))
	}))
	t.Cleanup(server.Close)

	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err)

	return &Clientsets{Kubernetes: client}
}
