//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// newTestRabbitmqCluster builds a rabbitmqCluster with the given spec.replicas. Pass nil to omit it.
func newTestRabbitmqCluster(replicas any) *rabbitmqCluster {
	spec := map[string]any{
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
		},
	}
	if replicas != nil {
		spec["replicas"] = replicas
	}

	obj := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "test-rabbitmqcluster", "namespace": "default"},
		"spec":     spec,
	}}
	obj.SetGroupVersionKind(rabbitmqClusterGVK)

	return &rabbitmqCluster{obj}
}

func TestRabbitmqCluster_GetReplicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		replicas any
		want     values.Replicas
		wantErr  bool
	}{
		{name: "int64", replicas: int64(3), want: values.AbsoluteReplicas(3)},
		{name: "float64 from the admission webhook", replicas: float64(3), want: values.AbsoluteReplicas(3)},
		{name: "scaled down", replicas: int64(0), want: values.AbsoluteReplicas(0)},
		{name: "unset uses the default of the CRD", replicas: nil, want: values.AbsoluteReplicas(1)},
		{name: "wrong type", replicas: "three", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := newTestRabbitmqCluster(test.replicas).getReplicas()
			if test.wantErr {
				var unexpectedTypeErr *UnexpectedReplicasTypeError
				require.ErrorAs(t, err, &unexpectedTypeErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestRabbitmqCluster_SetReplicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		current     any
		target      int32
		wantRefused bool
	}{
		{name: "to 0", current: int64(3), target: 0},
		{name: "from 0 back to the previous count", current: int64(0), target: 3},
		{name: "same count", current: int64(3), target: 3},
		{name: "scale up", current: int64(1), target: 3},
		{name: "unset to 0", current: nil, target: 0},
		{name: "to fewer nodes", current: int64(3), target: 1, wantRefused: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cluster := newTestRabbitmqCluster(test.current)
			before := cluster.DeepCopy()

			err := cluster.setReplicas(test.target)
			if test.wantRefused {
				var refusedErr *ScalingRefusedError
				require.ErrorAs(t, err, &refusedErr)
				assert.Equal(t, before.Object, cluster.Object)

				return
			}

			require.NoError(t, err)

			got, err := cluster.getReplicas()
			require.NoError(t, err)
			assert.Equal(t, values.AbsoluteReplicas(test.target), got)
		})
	}
}

func TestRabbitmqCluster_OperatorIgnoresReplicas(t *testing.T) {
	t.Parallel()

	pause := func(value string) func(*testing.T, *rabbitmqCluster) {
		return func(_ *testing.T, cluster *rabbitmqCluster) {
			cluster.SetLabels(map[string]string{"rabbitmq.com/pauseReconciliation": value})
		}
	}
	override := func(field string, value any) func(*testing.T, *rabbitmqCluster) {
		return func(t *testing.T, cluster *rabbitmqCluster) {
			t.Helper()
			require.NoError(t, unstructured.SetNestedField(cluster.Object, value, "spec", "override", "statefulSet", "spec", field))
		}
	}

	tests := []struct {
		name       string
		setUp      func(*testing.T, *rabbitmqCluster)
		wantReason string
	}{
		{name: "label is true", setUp: pause("true"), wantReason: "rabbitmq.com/pauseReconciliation"},
		{name: "label is false", setUp: pause("false")},
		{name: "override sets the replicas", setUp: override("replicas", int64(3)), wantReason: "spec.override.statefulSet.spec.replicas"},
		{name: "override sets something else", setUp: override("podManagementPolicy", "OrderedReady")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			down := newTestRabbitmqCluster(int64(3))
			test.setUp(t, down)
			before := down.DeepCopy()

			_, err := (&replicaScaledWorkload{down}).ScaleDown(values.AbsoluteReplicas(0), nil)
			if test.wantReason == "" {
				require.NoError(t, err)
			} else {
				var refusedErr *ScalingRefusedError
				require.ErrorAs(t, err, &refusedErr)
				assert.Contains(t, err.Error(), test.wantReason)
				assert.Equal(t, before.Object, down.Object)
			}

			// Scaling up is never refused, even if the operator ignores spec.replicas.
			stopped := newTestRabbitmqCluster(int64(0))
			test.setUp(t, stopped)

			workload := &replicaScaledWorkload{stopped}
			setOriginalReplicas(values.AbsoluteReplicas(3), workload)

			_, err = workload.ScaleUp(nil)
			require.NoError(t, err)

			replicas, err := stopped.getReplicas()
			require.NoError(t, err)
			assert.Equal(t, values.AbsoluteReplicas(3), replicas)
		})
	}
}

func TestRabbitmqCluster_ScaleDownTwiceThenUp(t *testing.T) {
	t.Parallel()

	cluster := newTestRabbitmqCluster(int64(3))
	workload := &replicaScaledWorkload{cluster}

	summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
	require.NoError(t, err)
	assert.True(t, summary.IsUpdateNeeded)
	assert.InDelta(t, 1.5, summary.SavedResources.TotalCPU(), 1e-9)
	assert.InDelta(t, 3*1024*1024*1024, summary.SavedResources.TotalMemory(), 1)

	summary, err = workload.ScaleDown(values.AbsoluteReplicas(0), nil)
	require.NoError(t, err)
	assert.False(t, summary.IsUpdateNeeded)
	assert.Equal(t, "3", cluster.GetAnnotations()[annotationOriginalReplicas])

	summary, err = workload.ScaleUp(nil)
	require.NoError(t, err)
	assert.True(t, summary.IsUpdateNeeded)
	assert.NotContains(t, cluster.GetAnnotations(), annotationOriginalReplicas)

	replicas, err := cluster.getReplicas()
	require.NoError(t, err)
	assert.Equal(t, values.AbsoluteReplicas(3), replicas)
}

func TestRabbitmqCluster_ScaleUp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		current    int64
		original   int32
		beforeZero string
		pauseLabel bool
		want       int32
		wantWarn   bool
	}{
		{name: "operator has not recorded the replicas yet", current: 0, original: 3, want: 3},
		{name: "operator recorded the same replicas", current: 0, original: 3, beforeZero: "3", want: 3},
		{name: "replicas were raised while scaled down", current: 0, original: 5, beforeZero: "3", want: 3, wantWarn: true},
		{name: "replicas were lowered while scaled down", current: 0, original: 1, beforeZero: "3", want: 3, wantWarn: true},
		{name: "raise was rejected and not scaled down again", current: 5, original: 3, beforeZero: "3", want: 3, wantWarn: true},
		{name: "cluster already runs with more nodes", current: 5, original: 3, want: 5},
		{name: "operator record is not a number", current: 0, original: 3, beforeZero: "three", want: 3},
		{name: "operator record is 0", current: 0, original: 3, beforeZero: "0", want: 3},
		{name: "operator was told to ignore the cluster", current: 0, original: 3, beforeZero: "3", pauseLabel: true, want: 3, wantWarn: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cluster := newTestRabbitmqCluster(test.current)
			if test.beforeZero != "" {
				cluster.SetAnnotations(map[string]string{"rabbitmq.com/before-zero-replicas-configured": test.beforeZero})
			}

			if test.pauseLabel {
				cluster.SetLabels(map[string]string{"rabbitmq.com/pauseReconciliation": "true"})
			}

			workload := &replicaScaledWorkload{cluster}
			setOriginalReplicas(values.AbsoluteReplicas(test.original), workload)

			var logs bytes.Buffer

			summary, err := workload.ScaleUp(slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, err)
			assert.True(t, summary.IsUpdateNeeded)
			assert.Equal(t, values.AbsoluteReplicas(test.want), summary.To)
			assert.Equal(t, test.wantWarn, strings.Contains(logs.String(), "level=WARN"))
			assert.NotContains(t, cluster.GetAnnotations(), annotationOriginalReplicas)

			replicas, err := cluster.getReplicas()
			require.NoError(t, err)
			assert.Equal(t, values.AbsoluteReplicas(test.want), replicas)
		})
	}
}

func TestRabbitmqCluster_SavedResourcesWithoutRequests(t *testing.T) {
	t.Parallel()

	cluster := newTestRabbitmqCluster(int64(3))
	unstructured.RemoveNestedField(cluster.Object, "spec", "resources")

	saved := cluster.getSavedResourcesRequests(3)
	assert.Zero(t, saved.TotalCPU())
	assert.Zero(t, saved.TotalMemory())
}

func TestRabbitmqCluster_CopyAndCompare(t *testing.T) {
	t.Parallel()

	cluster := newTestRabbitmqCluster(int64(3))

	workloadCopy, err := cluster.Copy()
	require.NoError(t, err)

	diff, err := cluster.Compare(workloadCopy)
	require.NoError(t, err)
	assert.Empty(t, diff)

	require.NoError(t, cluster.setReplicas(0))

	diff, err = cluster.Compare(workloadCopy)
	require.NoError(t, err)
	require.Len(t, diff, 1)
	assert.Equal(t, "/spec/replicas", diff[0].Path)
	assert.EqualValues(t, 3, diff[0].Value)

	_, err = cluster.Compare(&valueScaledWorkload{newTestCnpgCluster("off")})
	require.Error(t, err)
}

func TestRabbitmqCluster_GVK(t *testing.T) {
	t.Parallel()

	want := schema.GroupVersionKind{Group: "rabbitmq.com", Version: "v1beta1", Kind: "RabbitmqCluster"}
	assert.Equal(t, want, newTestRabbitmqCluster(int64(3)).GroupVersionKind())
}

func TestRabbitmqCluster_GetRegetAndUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := &fakeUnstructuredClient{object: newTestRabbitmqCluster(int64(3)).Unstructured}
	clientsets := &Clientsets{Client: client}

	workloads, err := GetWorkloads("rabbitmqclusters", "default", clientsets, ctx)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	assert.Equal(t, "test-rabbitmqcluster", workloads[0].GetName())

	wrapper, ok := workloads[0].(*replicaScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &rabbitmqCluster{}, wrapper.replicaScaledResource)

	otherNamespace, err := GetWorkloads("rabbitmqclusters", "other", clientsets, ctx)
	require.NoError(t, err)
	assert.Empty(t, otherNamespace)

	client.object.SetResourceVersion("2")
	require.NoError(t, workloads[0].Reget(clientsets, ctx))
	require.NoError(t, workloads[0].Update(clientsets, ctx))
	assert.Equal(t, "2", client.updated.GetResourceVersion())
}

func TestRabbitmqCluster_ListErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		listErr error
		wantErr bool
	}{
		{
			name:    "missing CRD is skipped",
			listErr: &apimeta.NoKindMatchError{GroupKind: rabbitmqClusterGVK.GroupKind()},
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

			workloads, err := GetWorkloads("rabbitmqclusters", "", clientsets, context.Background())
			assert.Empty(t, workloads)

			if test.wantErr {
				require.ErrorIs(t, err, test.listErr)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestRabbitmqCluster_ParseFromBytes(t *testing.T) {
	t.Parallel()

	raw, err := newTestRabbitmqCluster(int64(3)).MarshalJSON()
	require.NoError(t, err)

	workload, err := ParseWorkloadFromRawObject("rabbitmqcluster", raw)
	require.NoError(t, err)
	assert.Equal(t, "test-rabbitmqcluster", workload.GetName())

	wrapper, ok := workload.(*replicaScaledWorkload)
	require.True(t, ok)
	assert.IsType(t, &rabbitmqCluster{}, wrapper.replicaScaledResource)

	_, err = ParseWorkloadFromRawObject("rabbitmqcluster", []byte("{"))
	require.Error(t, err)
}
