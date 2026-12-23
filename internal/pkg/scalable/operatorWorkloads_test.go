package scalable

import (
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestFilterExcluded_OwnedStatefulSets checks that the StatefulSets of these operators are left alone
// even when only statefulsets are scanned, since the operator would undo the scaling.
func TestFilterExcluded_OwnedStatefulSets(t *testing.T) {
	t.Parallel()

	for _, owner := range []*unstructured.Unstructured{
		newTestRabbitmqCluster(int64(3)).Unstructured,
		newTestElasticsearch("").Unstructured,
		newTestRedis("").Unstructured,
		newTestRedisReplication("").Unstructured,
		newTestRedisSentinel("").Unstructured,
	} {
		t.Run(owner.GetKind(), func(t *testing.T) {
			t.Parallel()

			owned := &replicaScaledWorkload{&statefulSet{&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name: "owned", Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, owner.GroupVersionKind())},
			}}}}
			plain := &replicaScaledWorkload{&statefulSet{&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name: "plain", Namespace: "default",
			}}}}

			got := FilterExcluded(
				[]Workload{owned, plain}, nil, util.ExcludeNamespaceFilter{}, util.ExcludeWorkloadFilter{},
				map[string]*metrics.NamespaceMetricsHolder{}, nil, nil,
			)

			assert.Equal(t, []Workload{plain}, got)
		})
	}
}

// TestOperatorWorkloads_KeepUnknownFields checks that scaling down and up saves the resource with every
// field and annotation it had, also the ones the downscaler doesn't know.
func TestOperatorWorkloads_KeepUnknownFields(t *testing.T) {
	t.Parallel()

	tests := map[string]func() (Workload, *unstructured.Unstructured){
		"RabbitmqCluster": func() (Workload, *unstructured.Unstructured) {
			c := newTestRabbitmqCluster(int64(3))
			return &replicaScaledWorkload{c}, c.Unstructured
		},
		"Elasticsearch": func() (Workload, *unstructured.Unstructured) {
			e := newTestElasticsearch("false")
			return &valueScaledWorkload{e}, e.Unstructured
		},
		"Redis": func() (Workload, *unstructured.Unstructured) {
			r := newTestRedis("")
			return &valueScaledWorkload{r}, r.Unstructured
		},
		"RedisReplication": func() (Workload, *unstructured.Unstructured) {
			r := newTestRedisReplication("")
			return &valueScaledWorkload{r}, r.Unstructured
		},
		"RedisSentinel": func() (Workload, *unstructured.Unstructured) {
			r := newTestRedisSentinel("")
			return &valueScaledWorkload{r}, r.Unstructured
		},
	}

	for name, newWorkload := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workload, object := newWorkload()

			annotations := object.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}

			annotations["example.com/unknown"] = "kept"
			object.SetAnnotations(annotations)
			object.SetLabels(map[string]string{"app": "test"})
			object.SetFinalizers([]string{"example.com/finalizer"})
			require.NoError(t, unstructured.SetNestedField(object.Object, "kept", "spec", "unknown", "field"))
			require.NoError(t, unstructured.SetNestedField(object.Object, "kept", "status", "unknown"))

			before := object.DeepCopy()
			client := &fakeUnstructuredClient{object: object}
			clientsets := &Clientsets{Client: client}

			_, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			require.NoError(t, workload.Update(clientsets, t.Context()))
			assert.NotEqual(t, before.Object, client.updated.Object)

			_, err = workload.ScaleUp(nil)
			require.NoError(t, err)
			require.NoError(t, workload.Update(clientsets, t.Context()))
			assert.Equal(t, before.Object, client.updated.Object)
		})
	}
}
