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

// newTestRedisReplication builds a redisReplication with the given skip annotation value.
// Pass "" to omit the annotation entirely.
func newTestRedisReplication(skipVal string) *redisReplication {
	metadata := map[string]any{"name": "test-redisreplication", "namespace": "default"}
	if skipVal != "" {
		metadata["annotations"] = map[string]any{redisReplicationSkipAnnotation: skipVal}
	}

	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": metadata}}
	obj.SetGroupVersionKind(redisReplicationGVK)

	return &redisReplication{Unstructured: obj}
}

func TestRedisReplication_GetValue(t *testing.T) {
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

			current, target, err := newTestRedisReplication(test.skipVal).getValue()
			require.NoError(t, err)
			assert.Equal(t, test.wantCurrent, current)
			assert.Equal(t, values.BooleanReplicas(true), target)
		})
	}
}

func TestRedisReplication_SetValue(t *testing.T) {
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

			resource := newTestRedisReplication("false")

			err := resource.setValue(test.value)
			if test.wantErr {
				var invalidReplicaTypeError *values.InvalidReplicaTypeError
				require.ErrorAs(t, err, &invalidReplicaTypeError)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, resource.GetAnnotations()["redisreplication.opstreelabs.in/skip-reconcile"])

			if test.want == "" {
				assert.NotContains(t, resource.GetAnnotations(), "redisreplication.opstreelabs.in/skip-reconcile")
			}
		})
	}
}

func TestRedisReplication_ScaleDownTwiceThenUp(t *testing.T) {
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

			resource := newTestRedisReplication(test.initial)
			require.NoError(t, unstructured.SetNestedField(resource.Object, "kept", "metadata", "annotations", "example.com/other"))

			workload := &valueScaledWorkload{resource}

			summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, "true", resource.GetAnnotations()[redisReplicationSkipAnnotation])
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
			assert.Zero(t, summary.SavedResources.TotalCPU())
			assert.Zero(t, summary.SavedResources.TotalMemory())

			summary, err = workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			assert.False(t, summary.IsUpdateNeeded)

			summary, err = workload.ScaleUp(nil)
			require.NoError(t, err)
			assert.Equal(t, test.wantUpdateNeeded, summary.IsUpdateNeeded)
			assert.Equal(t, test.wantAfterUp, resource.GetAnnotations()[redisReplicationSkipAnnotation])
			assert.NotContains(t, resource.GetAnnotations(), annotationOriginalReplicas)
			assert.Equal(t, "kept", resource.GetAnnotations()["example.com/other"])
		})
	}
}

func TestRedisReplication_ScaleDownOnlyToZero(t *testing.T) {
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

			resource := newTestRedisReplication(test.initial)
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

func TestRedisReplication_CopyAndCompare(t *testing.T) {
	t.Parallel()

	original := newTestRedisReplication("false")

	workloadCopy, err := original.Copy()
	require.NoError(t, err)

	diff, err := original.Compare(workloadCopy)
	require.NoError(t, err)
	assert.Empty(t, diff)

	require.NoError(t, original.setValue(values.BooleanReplicas(true)))
	assert.Equal(t, "false", workloadCopy.GetAnnotations()[redisReplicationSkipAnnotation])

	diff, err = original.Compare(workloadCopy)
	require.NoError(t, err)
	require.Len(t, diff, 1)
	assert.Equal(t, "/metadata/annotations/"+strings.ReplaceAll(redisReplicationSkipAnnotation, "/", "~1"), diff[0].Path)
	assert.Equal(t, "false", diff[0].Value)

	_, err = original.Compare(&valueScaledWorkload{newTestCnpgCluster("off")})
	require.Error(t, err)
}

func TestRedisReplication_MustScaleChildren(t *testing.T) {
	t.Parallel()

	assert.True(t, MustScaleChildren(&valueScaledWorkload{newTestRedisReplication("")}))
}

func TestRedisReplication_Owns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ownerRefs []metav1.OwnerReference
		wantOwned bool
	}{
		{
			name:      "controller true with matching kind and name is owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisReplication", Name: "test-redisreplication", Controller: ptr.To(true)}},
			wantOwned: true,
		},
		{
			name:      "matching kind but different name is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisReplication", Name: "other", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching name but different kind is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "OtherKind", Name: "test-redisreplication", Controller: ptr.To(true)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller false is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisReplication", Name: "test-redisreplication", Controller: ptr.To(false)}},
			wantOwned: false,
		},
		{
			name:      "matching kind and name but controller nil is not owned",
			ownerRefs: []metav1.OwnerReference{{Kind: "RedisReplication", Name: "test-redisreplication"}},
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
			assert.Equal(t, test.wantOwned, newTestRedisReplication("").owns(sts))
		})
	}
}

func TestRedisReplication_GetChildren(t *testing.T) {
	t.Parallel()

	owner := []metav1.OwnerReference{{Kind: "RedisReplication", Name: "test-redisreplication", Controller: ptr.To(true)}}
	workload := &valueScaledWorkload{newTestRedisReplication("")}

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

func TestRedisReplication_GVK(t *testing.T) {
	t.Parallel()

	want := schema.GroupVersionKind{Group: "redis.redis.opstreelabs.in", Version: "v1beta2", Kind: "RedisReplication"}
	assert.Equal(t, want, newTestRedisReplication("").GroupVersionKind())
}

func TestRedisReplication_GetRegetAndUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := &fakeUnstructuredClient{object: newTestRedisReplication("").Unstructured}
	clientsets := &Clientsets{Client: client}

	workloads, err := GetWorkloads("redisreplications", "default", clientsets, ctx)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	assert.Equal(t, "test-redisreplication", workloads[0].GetName())

	wrapper, ok := workloads[0].(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &redisReplication{}, wrapper.valueScaledResource)

	otherNamespace, err := GetWorkloads("redisreplications", "other", clientsets, ctx)
	require.NoError(t, err)
	assert.Empty(t, otherNamespace)

	client.object.SetResourceVersion("2")
	require.NoError(t, workloads[0].Reget(clientsets, ctx))
	require.NoError(t, workloads[0].Update(clientsets, ctx))
	assert.Equal(t, "2", client.updated.GetResourceVersion())
}

func TestRedisReplication_ListErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		listErr error
		wantErr bool
	}{
		{
			name:    "missing CRD is skipped",
			listErr: &apimeta.NoKindMatchError{GroupKind: redisReplicationGVK.GroupKind()},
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

			workloads, err := GetWorkloads("redisreplications", "", clientsets, context.Background())
			assert.Empty(t, workloads)

			if test.wantErr {
				require.ErrorIs(t, err, test.listErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestRedisReplication_ParseFromBytes(t *testing.T) {
	t.Parallel()

	raw, err := newTestRedisReplication("").MarshalJSON()
	require.NoError(t, err)

	workload, err := ParseWorkloadFromRawObject("redisreplication", raw)
	require.NoError(t, err)
	assert.Equal(t, "test-redisreplication", workload.GetName())

	wrapper, ok := workload.(*valueScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &redisReplication{}, wrapper.valueScaledResource)

	_, err = ParseWorkloadFromRawObject("redisreplication", []byte("{"))
	require.Error(t, err)
}
