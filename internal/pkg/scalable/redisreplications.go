//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	appsv1 "k8s.io/api/apps/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// redisReplicationSkipAnnotation tells the redis-operator to leave a RedisReplication alone while it is "true".
// The operator keeps running and still handles every other resource.
const (
	redisReplicationSkipAnnotation = "redisreplication.opstreelabs.in/skip-reconcile"
	redisReplicationSkipValueOn    = "true"
)

//nolint:gochecknoglobals // package-level GVK required for unstructured client
var redisReplicationGVK = schema.GroupVersionKind{
	Group: redisGroup, Version: redisVersion, Kind: redisReplicationKind,
}

// redisReplication wraps an unstructured RedisReplication from the redis-operator, so the operator's API module
// isn't needed.
//
// It scales down by setting the redisreplication.opstreelabs.in/skip-reconcile annotation. That leaves the pods
// running, so the StatefulSets are scaled as well (see GetChildren).
//
// spec.clusterSize is left as it is. At 0, the operator can lose track of which pod is the master.
type redisReplication struct {
	*unstructured.Unstructured
}

// getRedisReplications is the getResourceFunc for RedisReplication.
func getRedisReplications(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   redisReplicationGVK.Group,
		Version: redisReplicationGVK.Version,
		Kind:    redisReplicationGVK.Kind + "List",
	})

	if err := clientsets.Client.List(ctx, list, ctrlclient.InNamespace(namespace)); err != nil {
		if apimeta.IsNoMatchError(err) {
			slog.Warn("redis-operator CRD not found in cluster, skipping", "kind", redisReplicationGVK.Kind, "error", err)
			return nil, nil
		}

		return nil, fmt.Errorf("failed to get redisreplications: %w", err)
	}

	results := make([]Workload, 0, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		setGroupVersionKindIfEmpty(&item, redisReplicationGVK)
		results = append(results, &valueScaledWorkload{&redisReplication{&item}})
	}

	return results, nil
}

// parseRedisReplicationFromBytes parses the admission review and returns the redisreplication wrapped in a Workload.
func parseRedisReplicationFromBytes(rawObject []byte) (Workload, error) {
	var u unstructured.Unstructured
	if err := json.Unmarshal(rawObject, &u); err != nil {
		return nil, fmt.Errorf("failed to decode redisreplication: %w", err)
	}

	return &valueScaledWorkload{&redisReplication{&u}}, nil
}

// getValue gets the current value of the skip annotation and the target downscale state for it.
// Nothing can fail reading an annotation, so err is always nil.
//
//nolint:nonamedreturns // clarifies which value is current and which is the downscale target
func (r *redisReplication) getValue() (currentValue, targetDownscaleState values.Replicas, err error) {
	current := r.GetAnnotations()[redisReplicationSkipAnnotation] == redisReplicationSkipValueOn

	return values.BooleanReplicas(current), values.BooleanReplicas(true), nil
}

// setValue sets the skip annotation to "true", or removes it.
//
// The operator copies annotations to the pods. Setting it to "false" would restart them just after they
// started.
func (r *redisReplication) setValue(value values.Replicas) error {
	skip, err := value.AsBool()
	if err != nil {
		return fmt.Errorf("failed to convert target value to bool: %w", err)
	}

	annotations := r.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}

	delete(annotations, redisReplicationSkipAnnotation)

	if skip {
		annotations[redisReplicationSkipAnnotation] = redisReplicationSkipValueOn
	}

	r.SetAnnotations(annotations)

	return nil
}

// validateDownscaleReplicas refuses every downscale replicas value other than 0.
//
// The StatefulSets are scaled to the same number. That could remove the master, and the operator doesn't
// choose a new one, so only a full stop is safe.
func (r *redisReplication) validateDownscaleReplicas(downscaleReplicas values.Replicas) error {
	replicas, err := downscaleReplicas.AsInt32()
	if err != nil || replicas != 0 {
		return newScalingRefusedError(r.GetKind(), r.GetNamespace(), r.GetName(),
			fmt.Sprintf("it can only be scaled down to 0 replicas, not to %s", downscaleReplicas))
	}

	return nil
}

// GetChildren returns the StatefulSets the operator created for this RedisReplication: one for Redis,
// and one for Sentinel if spec.sentinel is set.
func (r *redisReplication) GetChildren(ctx context.Context, clientsets *Clientsets) ([]Workload, error) {
	list, err := clientsets.Kubernetes.AppsV1().StatefulSets(r.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list statefulsets for redisreplication %s/%s: %w", r.GetNamespace(), r.GetName(), err)
	}

	results := make([]Workload, 0, 1)

	for i := range list.Items {
		sts := &list.Items[i]
		if !r.owns(sts) {
			continue
		}

		setGroupVersionKindIfEmpty(sts, appsv1.SchemeGroupVersion.WithKind(statefulSetKind))
		results = append(results, &replicaScaledWorkload{&statefulSet{sts}})
	}

	return results, nil
}

// owns reports whether obj is controlled by this RedisReplication, matched via its controlling owner reference.
func (r *redisReplication) owns(obj metav1.Object) bool {
	for _, owner := range obj.GetOwnerReferences() {
		if owner.Controller == nil || !*owner.Controller {
			continue
		}

		if owner.Kind == redisReplicationKind && owner.Name == r.GetName() {
			return true
		}
	}

	return false
}

// MustScaleChildren reports that the StatefulSets must always be scaled alongside the RedisReplication,
// regardless of the scale-children scope setting (see GetChildren).
func (r *redisReplication) MustScaleChildren() bool {
	return true
}

// logUpscaleSuccessful logs the skip annotation transition for an upscale.
func (r *redisReplication) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled up", "skip-reconcile", r, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the skip annotation transition for a downscale.
func (r *redisReplication) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled down", "skip-reconcile", r, summary, dryRun, logger)
}

// getSavedResourcesRequests returns zero, since the savings are counted on the StatefulSets.
func (r *redisReplication) getSavedResourcesRequests() *metrics.SavedResources {
	return metrics.NewSavedResources(0, 0)
}

// Copy creates a deep copy of the workload.
func (r *redisReplication) Copy() (Workload, error) {
	if r.Object == nil {
		return nil, newNilUnderlyingObjectError(r.GetKind())
	}

	return &valueScaledWorkload{
		valueScaledResource: &redisReplication{
			Unstructured: r.DeepCopy(),
		},
	}, nil
}

// Compare compares the workload with another workload and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen // short names are ok for the workflow of this function
func (r *redisReplication) Compare(workloadCopy Workload) (jsondiff.Patch, error) {
	vswCopy, ok := workloadCopy.(*valueScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*valueScaledWorkload)(nil), workloadCopy)
	}

	rCopy, ok := vswCopy.valueScaledResource.(*redisReplication)
	if !ok {
		return nil, newExpectTypeGotTypeError((*redisReplication)(nil), vswCopy.valueScaledResource)
	}

	if r.Object == nil || rCopy.Object == nil {
		return nil, newNilUnderlyingObjectError(r.GetKind())
	}

	diff, err := jsondiff.Compare(r.Object, rCopy.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to compare %s: %w", r.GetKind(), err)
	}

	return diff, nil
}

// Reget regets the workload to ensure the latest state.
func (r *redisReplication) Reget(clientsets *Clientsets, ctx context.Context) error {
	fresh := &unstructured.Unstructured{}
	setGroupVersionKindIfEmpty(fresh, redisReplicationGVK)

	err := clientsets.Client.Get(ctx, ctrlclient.ObjectKey{Namespace: r.GetNamespace(), Name: r.GetName()}, fresh)
	if err != nil {
		return fmt.Errorf("failed to get %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	r.Unstructured = fresh

	return nil
}

// Update updates the resource with all changes made to it.
func (r *redisReplication) Update(clientsets *Clientsets, ctx context.Context) error {
	err := clientsets.Client.Update(ctx, r.Unstructured)
	if err != nil {
		return fmt.Errorf("failed to update %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	return nil
}
