//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

// newTestElasticsearch builds an elasticsearch with the given pause annotation value.
// Pass "" to omit the annotation entirely.
func newTestElasticsearch(pauseVal string) *elasticsearch {
	metadata := map[string]any{"name": "test-elasticsearch", "namespace": "default"}
	if pauseVal != "" {
		metadata["annotations"] = map[string]any{elasticsearchPauseAnnotation: pauseVal}
	}

	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": metadata}}
	obj.SetGroupVersionKind(elasticsearchGVK)

	return &elasticsearch{Unstructured: obj}
}

func TestElasticsearch_GetValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		pauseVal    string
		wantCurrent values.Replicas
	}{
		{name: "annotation true", pauseVal: "true", wantCurrent: values.BooleanReplicas(true)},
		{name: "annotation false", pauseVal: "false", wantCurrent: values.BooleanReplicas(false)},
		{name: "annotation absent", pauseVal: "", wantCurrent: values.BooleanReplicas(false)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			current, target, err := newTestElasticsearch(test.pauseVal).getValue()
			require.NoError(t, err)
			assert.Equal(t, test.wantCurrent, current)
			assert.Equal(t, values.BooleanReplicas(true), target)
		})
	}
}

func TestElasticsearch_SetValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   values.Replicas
		want    string
		wantErr bool
	}{
		{name: "scale down", value: values.BooleanReplicas(true), want: "true"},
		{name: "scale up", value: values.BooleanReplicas(false), want: "false"},
		{name: "wrong type", value: values.AbsoluteReplicas(5), wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resource := newTestElasticsearch("")

			err := resource.setValue(test.value)
			if test.wantErr {
				var invalidReplicaTypeError *values.InvalidReplicaTypeError
				require.ErrorAs(t, err, &invalidReplicaTypeError)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, resource.GetAnnotations()["eck.k8s.elastic.co/pause-orchestration"])
		})
	}
}

func TestElasticsearch_ScaleDownTwiceThenUp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		initial          string
		wantUpdateNeeded bool
		wantAfterUp      string
	}{
		{name: "annotation absent", initial: "", wantUpdateNeeded: true, wantAfterUp: "false"},
		{name: "annotation false", initial: "false", wantUpdateNeeded: true, wantAfterUp: "false"},
		{name: "annotation already set by a user is kept", initial: "true", wantUpdateNeeded: false, wantAfterUp: "true"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resource := newTestElasticsearch(test.initial)
			require.NoError(t, unstructured.SetNestedField(resource.Object, "kept", "metadata", "annotations", "example.com/other"))

			workload := &valueScaledWorkload{resource}

			summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, "true", resource.GetAnnotations()[elasticsearchPauseAnnotation])
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
			assert.Zero(t, summary.SavedResources.TotalCPU())
			assert.Zero(t, summary.SavedResources.TotalMemory())

			summary, err = workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.False(t, summary.IsUpdateNeeded)

			summary, err = workload.ScaleUp(nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, test.wantAfterUp, resource.GetAnnotations()[elasticsearchPauseAnnotation])
			assert.NotContains(t, resource.GetAnnotations(), annotationOriginalReplicas)
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
		})
	}
}

func TestElasticsearch_ScaleDownOnlyToZero(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		initial           string
		downscaleReplicas values.Replicas
	}{
		{name: "1 replica", initial: "", downscaleReplicas: values.AbsoluteReplicas(1)},
		{name: "percentage", initial: "", downscaleReplicas: values.PercentageReplicas(50)},
		{name: "annotation already true", initial: "true", downscaleReplicas: values.AbsoluteReplicas(1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resource := newTestElasticsearch(test.initial)
			before := resource.DeepCopy()

			summary, err := (&valueScaledWorkload{resource}).ScaleDown(test.downscaleReplicas, nil)

			var refusedErr *ScalingRefusedError
			require.ErrorAs(t, err, &refusedErr)
			assert.False(t, summary.IsUpdateNeeded)
			assert.NotNil(t, summary.SavedResources)
			assert.Equal(t, before.Object, resource.Object)
		})
	}
}

func TestElasticsearch_CopyAndCompare(t *testing.T) {
	t.Parallel()

	original := newTestElasticsearch("false")

	workloadCopy, err := original.Copy()
	require.NoError(t, err)

	diff, err := original.Compare(workloadCopy)
	require.NoError(t, err)
	assert.Empty(t, diff)

	require.NoError(t, original.setValue(values.BooleanReplicas(true)))
	assert.Equal(t, "false", workloadCopy.GetAnnotations()[elasticsearchPauseAnnotation])

	diff, err = original.Compare(workloadCopy)
	require.NoError(t, err)
	require.Len(t, diff, 1)
	assert.Equal(t, "/metadata/annotations/"+strings.ReplaceAll(elasticsearchPauseAnnotation, "/", "~1"), diff[0].Path)
	assert.Equal(t, "false", diff[0].Value)

	_, err = original.Compare(&valueScaledWorkload{newTestCnpgCluster("off")})
	require.Error(t, err)
}

func TestElasticsearch_MustScaleChildren(t *testing.T) {
	t.Parallel()

	assert.True(t, MustScaleChildren(&valueScaledWorkload{newTestElasticsearch("")}))
}

func TestElasticsearch_Owns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ownerRefs []metav1.OwnerReference
		wantOwned bool
	}{
		{
			name:      "controller true with matching kind and name is owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "test-elasticsearch", Controller: ptr.To(true)}},
			wantOwned: true,
		},
		{
			name:      "matching kind but different name is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "other", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching name but different kind is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "OtherKind", Name: "test-elasticsearch", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller false is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "test-elasticsearch", Controller: ptr.To(false)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller nil is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "test-elasticsearch"}},
			wantOwned: false,
		},
		{
			name:      "no owner references is not owned",
			ownerRefs: nil,
			wantOwned: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{OwnerReferences: test.ownerRefs}}
			assert.Equal(t, test.wantOwned, newTestElasticsearch("").owns(sts))
		})
	}
}

func TestElasticsearch_GetChildren(t *testing.T) {
	t.Parallel()

	owner := []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "test-elasticsearch", Controller: ptr.To(true)}}
	workload := &valueScaledWorkload{newTestElasticsearch("")}

	children, err := workload.GetChildren(context.Background(), newTestStatefulSetClientsets(t, http.StatusOK,
		appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "owned-1", OwnerReferences: owner}},
		appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "unowned"}},
		appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "owned-2", OwnerReferences: owner}},
	))
	require.NoError(t, err)
	require.Len(t, children, 2)
	assert.Equal(t, "owned-1", children[0].GetName())
	assert.Equal(t, "owned-2", children[1].GetName())
	assert.Equal(t, statefulSetKind, children[0].GroupVersionKind().Kind)

	_, err = workload.GetChildren(context.Background(), newTestStatefulSetClientsets(t, http.StatusForbidden))
	require.Error(t, err)
}

func TestElasticsearch_ScaleUpChildren(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		current int32
		want    int32
	}{
		{name: "still scaled down", current: 0, want: 3},
		{name: "operator already set a higher count", current: 5, want: 5},
		{name: "operator already set a lower count", current: 2, want: 3},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			clientsets := newTestStatefulSetClientsets(t, http.StatusOK, appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "owned",
					Annotations:     map[string]string{annotationOriginalReplicas: "3"},
					OwnerReferences: []metav1.OwnerReference{{Kind: "Elasticsearch", Name: "test-elasticsearch", Controller: ptr.To(true)}},
				},
				Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(test.current)},
			})

			children, err := newTestElasticsearch("").GetChildren(context.Background(), clientsets)
			require.NoError(t, err)
			require.Len(t, children, 1)

			child, ok := children[0].(*replicaScaledWorkload)
			require.True(t, ok)

			summary, err := child.ScaleUp(nil)
			require.NoError(t, err)
			assert.Equal(t, values.AbsoluteReplicas(test.want), summary.To)

			replicas, err := child.getReplicas()
			require.NoError(t, err)
			assert.Equal(t, values.AbsoluteReplicas(test.want), replicas)
			assert.NotContains(t, child.GetAnnotations(), annotationOriginalReplicas)
		})
	}
}

func TestElasticsearch_GVK(t *testing.T) {
	t.Parallel()

	want := schema.GroupVersionKind{Group: "elasticsearch.k8s.elastic.co", Version: "v1", Kind: "Elasticsearch"}
	assert.Equal(t, want, newTestElasticsearch("").GroupVersionKind())
}

func TestElasticsearch_GetRegetAndUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := &fakeUnstructuredClient{object: newTestElasticsearch("").Unstructured}
	clientsets := &Clientsets{Client: client}

	workloads, err := GetWorkloads("elasticsearches", "default", clientsets, ctx)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	assert.Equal(t, "test-elasticsearch", workloads[0].GetName())

	wrapper, ok := workloads[0].(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &elasticsearch{}, wrapper.valueScaledResource)

	otherNamespace, err := GetWorkloads("elasticsearches", "other", clientsets, ctx)
	require.NoError(t, err)
	assert.Empty(t, otherNamespace)

	client.object.SetResourceVersion("2")
	require.NoError(t, workloads[0].Reget(clientsets, ctx))
	require.NoError(t, workloads[0].Update(clientsets, ctx))
	assert.Equal(t, "2", client.updated.GetResourceVersion())
}

func TestElasticsearch_ListErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		listErr error
		wantErr bool
	}{
		{
			name:    "missing CRD is skipped",
			listErr: &apimeta.NoKindMatchError{GroupKind: elasticsearchGVK.GroupKind()},
			wantErr: false,
		},
		{
			name:    "other errors are returned",
			listErr: assert.AnError,
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			clientsets := &Clientsets{Client: &fakeUnstructuredClient{listErr: test.listErr}}

			workloads, err := GetWorkloads("elasticsearches", "", clientsets, context.Background())
			assert.Empty(t, workloads)

			if test.wantErr {
				require.ErrorIs(t, err, test.listErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestElasticsearch_ParseFromBytes(t *testing.T) {
	t.Parallel()

	raw, err := newTestElasticsearch("").MarshalJSON()
	require.NoError(t, err)

	workload, err := ParseWorkloadFromRawObject("elasticsearch", raw)
	require.NoError(t, err)
	assert.Equal(t, "test-elasticsearch", workload.GetName())

	wrapper, ok := workload.(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &elasticsearch{}, wrapper.valueScaledResource)

	_, err = ParseWorkloadFromRawObject("elasticsearch", []byte("{"))
	require.Error(t, err)
}
