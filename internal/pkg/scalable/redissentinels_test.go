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

// newTestRedisSentinel builds a redisSentinel with the given skip annotation value.
// Pass "" to omit the annotation entirely.
func newTestRedisSentinel(skipVal string) *redisSentinel {
	metadata := map[string]any{"name": "test-redissentinel", "namespace": "default"}
	if skipVal != "" {
		metadata["annotations"] = map[string]any{redisSentinelSkipAnnotation: skipVal}
	}

	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": metadata}}
	obj.SetGroupVersionKind(redisSentinelGVK)

	return &redisSentinel{Unstructured: obj}
}

func TestRedisSentinel_GetValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		skipVal     string
		wantCurrent values.Replicas
	}{
		{name: "annotation true", skipVal: "true", wantCurrent: values.BooleanReplicas(true)},
		{name: "annotation false", skipVal: "false", wantCurrent: values.BooleanReplicas(false)},
		{name: "annotation absent", skipVal: "", wantCurrent: values.BooleanReplicas(false)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			current, target, err := newTestRedisSentinel(test.skipVal).getValue()
			require.NoError(t, err)
			assert.Equal(t, test.wantCurrent, current)
			assert.Equal(t, values.BooleanReplicas(true), target)
		})
	}
}

func TestRedisSentinel_SetValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   values.Replicas
		want    string
		wantErr bool
	}{
		{name: "scale down", value: values.BooleanReplicas(true), want: "true"},
		{name: "scale up", value: values.BooleanReplicas(false), want: ""},
		{name: "wrong type", value: values.AbsoluteReplicas(5), wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resource := newTestRedisSentinel("false")

			err := resource.setValue(test.value)
			if test.wantErr {
				var invalidReplicaTypeError *values.InvalidReplicaTypeError
				require.ErrorAs(t, err, &invalidReplicaTypeError)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, resource.GetAnnotations()["redissentinel.opstreelabs.in/skip-reconcile"])

			if test.want == "" {
				assert.NotContains(t, resource.GetAnnotations(), "redissentinel.opstreelabs.in/skip-reconcile")
			}
		})
	}
}

func TestRedisSentinel_ScaleDownTwiceThenUp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		initial          string
		wantUpdateNeeded bool
		wantAfterUp      string
	}{
		{name: "annotation absent", initial: "", wantUpdateNeeded: true, wantAfterUp: ""},
		{name: "annotation false", initial: "false", wantUpdateNeeded: true, wantAfterUp: ""},
		{name: "annotation already set by a user is kept", initial: "true", wantUpdateNeeded: false, wantAfterUp: "true"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resource := newTestRedisSentinel(test.initial)
			require.NoError(t, unstructured.SetNestedField(resource.Object, "kept", "metadata", "annotations", "example.com/other"))

			workload := &valueScaledWorkload{resource}

			summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, "true", resource.GetAnnotations()[redisSentinelSkipAnnotation])
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
			assert.Zero(t, summary.SavedResources.TotalCPU())
			assert.Zero(t, summary.SavedResources.TotalMemory())

			summary, err = workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.False(t, summary.IsUpdateNeeded)

			summary, err = workload.ScaleUp(nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, test.wantAfterUp, resource.GetAnnotations()[redisSentinelSkipAnnotation])
			assert.NotContains(t, resource.GetAnnotations(), annotationOriginalReplicas)
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
		})
	}
}

func TestRedisSentinel_ScaleDownOnlyToZero(t *testing.T) {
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

			resource := newTestRedisSentinel(test.initial)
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

func TestRedisSentinel_CopyAndCompare(t *testing.T) {
	t.Parallel()

	original := newTestRedisSentinel("false")

	workloadCopy, err := original.Copy()
	require.NoError(t, err)

	diff, err := original.Compare(workloadCopy)
	require.NoError(t, err)
	assert.Empty(t, diff)

	require.NoError(t, original.setValue(values.BooleanReplicas(true)))
	assert.Equal(t, "false", workloadCopy.GetAnnotations()[redisSentinelSkipAnnotation])

	diff, err = original.Compare(workloadCopy)
	require.NoError(t, err)
	require.Len(t, diff, 1)
	assert.Equal(t, "/metadata/annotations/"+strings.ReplaceAll(redisSentinelSkipAnnotation, "/", "~1"), diff[0].Path)
	assert.Equal(t, "false", diff[0].Value)

	_, err = original.Compare(&valueScaledWorkload{newTestCnpgCluster("off")})
	require.Error(t, err)
}

func TestRedisSentinel_MustScaleChildren(t *testing.T) {
	t.Parallel()

	assert.True(t, MustScaleChildren(&valueScaledWorkload{newTestRedisSentinel("")}))
}

func TestRedisSentinel_Owns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ownerRefs []metav1.OwnerReference
		wantOwned bool
	}{
		{
			name:      "controller true with matching kind and name is owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisSentinel", Name: "test-redissentinel", Controller: ptr.To(true)}},
			wantOwned: true,
		},
		{
			name:      "matching kind but different name is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisSentinel", Name: "other", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching name but different kind is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "OtherKind", Name: "test-redissentinel", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller false is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisSentinel", Name: "test-redissentinel", Controller: ptr.To(false)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller nil is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisSentinel", Name: "test-redissentinel"}},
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
			assert.Equal(t, test.wantOwned, newTestRedisSentinel("").owns(sts))
		})
	}
}

func TestRedisSentinel_GetChildren(t *testing.T) {
	t.Parallel()

	owner := []metav1.OwnerReference{{Kind: "RedisSentinel", Name: "test-redissentinel", Controller: ptr.To(true)}}
	workload := &valueScaledWorkload{newTestRedisSentinel("")}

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

func TestRedisSentinel_GVK(t *testing.T) {
	t.Parallel()

	want := schema.GroupVersionKind{Group: "redis.redis.opstreelabs.in", Version: "v1beta2", Kind: "RedisSentinel"}
	assert.Equal(t, want, newTestRedisSentinel("").GroupVersionKind())
}

func TestRedisSentinel_GetRegetAndUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := &fakeUnstructuredClient{object: newTestRedisSentinel("").Unstructured}
	clientsets := &Clientsets{Client: client}

	workloads, err := GetWorkloads("redissentinels", "default", clientsets, ctx)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	assert.Equal(t, "test-redissentinel", workloads[0].GetName())

	wrapper, ok := workloads[0].(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &redisSentinel{}, wrapper.valueScaledResource)

	otherNamespace, err := GetWorkloads("redissentinels", "other", clientsets, ctx)
	require.NoError(t, err)
	assert.Empty(t, otherNamespace)

	client.object.SetResourceVersion("2")
	require.NoError(t, workloads[0].Reget(clientsets, ctx))
	require.NoError(t, workloads[0].Update(clientsets, ctx))
	assert.Equal(t, "2", client.updated.GetResourceVersion())
}

func TestRedisSentinel_ListErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		listErr error
		wantErr bool
	}{
		{
			name:    "missing CRD is skipped",
			listErr: &apimeta.NoKindMatchError{GroupKind: redisSentinelGVK.GroupKind()},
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

			workloads, err := GetWorkloads("redissentinels", "", clientsets, context.Background())
			assert.Empty(t, workloads)

			if test.wantErr {
				require.ErrorIs(t, err, test.listErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestRedisSentinel_ParseFromBytes(t *testing.T) {
	t.Parallel()

	raw, err := newTestRedisSentinel("").MarshalJSON()
	require.NoError(t, err)

	workload, err := ParseWorkloadFromRawObject("redissentinel", raw)
	require.NoError(t, err)
	assert.Equal(t, "test-redissentinel", workload.GetName())

	wrapper, ok := workload.(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &redisSentinel{}, wrapper.valueScaledResource)

	_, err = ParseWorkloadFromRawObject("redissentinel", []byte("{"))
	require.Error(t, err)
}
