//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// rabbitmqClusterDefaultReplicas mirrors the CRD default for spec.replicas.
const rabbitmqClusterDefaultReplicas = 1

// rabbitmqClusterBeforeZeroAnnotation holds the replicas a cluster had before it was scaled to 0. The
// operator writes it when it scales the StatefulSet to 0, and removes it once it scales back up.
// While it is set, the operator rejects every other count above 0.
const rabbitmqClusterBeforeZeroAnnotation = "rabbitmq.com/before-zero-replicas-configured"

// rabbitmqClusterPauseLabel makes the operator ignore every change to the cluster while it is "true".
const rabbitmqClusterPauseLabel = "rabbitmq.com/pauseReconciliation"

//nolint:gochecknoglobals // package-level GVK required for unstructured client
var rabbitmqClusterGVK = schema.GroupVersionKind{
	Group: rabbitmqGroup, Version: rabbitmqVersion, Kind: rabbitmqClusterKind,
}

// rabbitmqCluster wraps an unstructured RabbitmqCluster, so the operator's API module isn't needed.
//
// It scales by setting spec.replicas, and the operator scales the StatefulSet. From 0, the operator only
// accepts the number of replicas the cluster had before (see getUpscaleReplicas).
type rabbitmqCluster struct {
	*unstructured.Unstructured
}

// getRabbitmqClusters is the getResourceFunc for RabbitmqCluster.
func getRabbitmqClusters(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   rabbitmqClusterGVK.Group,
		Version: rabbitmqClusterGVK.Version,
		Kind:    rabbitmqClusterGVK.Kind + "List",
	})

	if err := clientsets.Client.List(ctx, list, ctrlclient.InNamespace(namespace)); err != nil {
		if apimeta.IsNoMatchError(err) {
			slog.Warn("rabbitmq cluster operator CRD not found in cluster, skipping", "kind", rabbitmqClusterGVK.Kind, "error", err)
			return nil, nil
		}

		return nil, fmt.Errorf("failed to get rabbitmqclusters: %w", err)
	}

	results := make([]Workload, 0, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		setGroupVersionKindIfEmpty(&item, rabbitmqClusterGVK)
		results = append(results, &replicaScaledWorkload{&rabbitmqCluster{&item}})
	}

	return results, nil
}

// parseRabbitmqClusterFromBytes parses the admission review and returns the rabbitmqcluster wrapped in a Workload.
func parseRabbitmqClusterFromBytes(rawObject []byte) (Workload, error) {
	var u unstructured.Unstructured
	if err := json.Unmarshal(rawObject, &u); err != nil {
		return nil, fmt.Errorf("failed to decode rabbitmqcluster: %w", err)
	}

	return &replicaScaledWorkload{&rabbitmqCluster{&u}}, nil
}

// getReplicas gets the current amount of replicas of the resource.
func (r *rabbitmqCluster) getReplicas() (values.Replicas, error) {
	val, found, err := unstructured.NestedFieldNoCopy(r.Object, "spec", "replicas")
	if err != nil {
		return nil, fmt.Errorf("failed to get spec.replicas for %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	if !found {
		return values.AbsoluteReplicas(rabbitmqClusterDefaultReplicas), nil
	}

	replicas, ok := unstructuredReplicasToInt32(val)
	if !ok {
		return nil, newUnexpectedReplicasTypeError(val, r.GetKind(), r.GetNamespace(), r.GetName())
	}

	return values.AbsoluteReplicas(replicas), nil
}

// getReplicasInt32 gets the current amount of replicas of the resource as an int32.
func (r *rabbitmqCluster) getReplicasInt32() (int32, error) {
	replicas, err := r.getReplicas()
	if err != nil {
		return 0, err
	}

	replicasInt32, err := replicas.AsInt32()
	if err != nil {
		return 0, fmt.Errorf("failed to convert current replicas to int32: %w", err)
	}

	return replicasInt32, nil
}

// setReplicas sets the amount of replicas on the resource.
//
// The count can only be lowered if the operator acts on it (see validateScaleDown). Going back to the
// recorded count is always allowed, since the cluster is at 0 then, whatever spec.replicas says.
func (r *rabbitmqCluster) setReplicas(replicas int32) error {
	current, err := r.getReplicasInt32()
	if err != nil {
		return err
	}

	beforeZero, hasRecord := r.getBeforeZeroReplicas()
	isRestore := hasRecord && replicas == beforeZero

	if replicas < current && !isRestore {
		if err := r.validateScaleDown(current, replicas); err != nil {
			return err
		}
	}

	if err := unstructured.SetNestedField(r.Object, int64(replicas), "spec", "replicas"); err != nil {
		return fmt.Errorf("failed to set spec.replicas for %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	return nil
}

// validateScaleDown returns an error if the cluster would keep running but count as scaled down.
//
// The operator can stop a whole cluster, but it can't remove only some of its nodes. It also ignores
// spec.replicas if it was told to leave the cluster alone, or if the StatefulSet override sets the
// replicas instead.
func (r *rabbitmqCluster) validateScaleDown(current, replicas int32) error {
	if replicas > 0 {
		return newScalingRefusedError(r.GetKind(), r.GetNamespace(), r.GetName(),
			fmt.Sprintf("the operator can't scale a cluster from %d to %d replicas, only to 0", current, replicas))
	}

	if r.GetLabels()[rabbitmqClusterPauseLabel] == "true" {
		return newScalingRefusedError(r.GetKind(), r.GetNamespace(), r.GetName(),
			fmt.Sprintf("the operator ignores changes to it while the label %s is \"true\"", rabbitmqClusterPauseLabel))
	}

	override, found, err := unstructured.NestedFieldNoCopy(r.Object, "spec", "override", "statefulSet", "spec", "replicas")
	if err != nil {
		return fmt.Errorf("failed to get spec.override.statefulSet.spec.replicas for %s %s/%s: %w",
			r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	if found && override != nil {
		return newScalingRefusedError(r.GetKind(), r.GetNamespace(), r.GetName(),
			"spec.override.statefulSet.spec.replicas is set, so the operator ignores spec.replicas")
	}

	return nil
}

// getUpscaleReplicas returns the replicas the operator accepts when scaling up.
//
// A running cluster with more nodes than before keeps them, because the operator can't remove nodes.
// A cluster at 0 gets the number the operator recorded. The operator rejects any other number, so the
// cluster would stay at 0 if someone changed it in the meantime.
func (r *rabbitmqCluster) getUpscaleReplicas(originalReplicas int32, logger *slog.Logger) (int32, error) {
	current, err := r.getReplicasInt32()
	if err != nil {
		return 0, err
	}

	if r.GetLabels()[rabbitmqClusterPauseLabel] == "true" {
		logger.Warn("the cluster has a label that tells its operator to ignore changes, it only starts once the label is removed",
			"label", rabbitmqClusterPauseLabel)
	}

	upscaleReplicas := max(originalReplicas, current)

	beforeZero, ok := r.getBeforeZeroReplicas()
	if !ok || beforeZero == upscaleReplicas {
		return upscaleReplicas, nil
	}

	logger.Warn("replicas were changed while the cluster was scaled down, restoring the old number because the operator accepts no other",
		"changedReplicas", upscaleReplicas, "restoredReplicas", beforeZero)

	return beforeZero, nil
}

// getBeforeZeroReplicas returns the replicas the operator recorded before it scaled the cluster to 0,
// and false if there is no usable record.
func (r *rabbitmqCluster) getBeforeZeroReplicas() (int32, bool) {
	beforeZero, err := strconv.ParseInt(r.GetAnnotations()[rabbitmqClusterBeforeZeroAnnotation], 10, 32)
	if err != nil || beforeZero <= 0 {
		return 0, false
	}

	return int32(beforeZero), true
}

// getSavedResourcesRequests returns the saved CPU and memory requests.
//
// They are set for each node in spec.resources. A value that is missing or can't be read counts as zero.
func (r *rabbitmqCluster) getSavedResourcesRequests(diffReplicas int32) *metrics.SavedResources {
	cpuReq, _, _ := unstructured.NestedString(r.Object, "spec", "resources", "requests", "cpu")
	memReq, _, _ := unstructured.NestedString(r.Object, "spec", "resources", "requests", "memory")

	totalCPU := parseQuantityAsFloat(&cpuReq) * float64(diffReplicas)
	totalMemory := parseQuantityAsFloat(&memReq) * float64(diffReplicas)

	return metrics.NewSavedResources(totalCPU, totalMemory)
}

// Copy creates a deep copy of the workload.
func (r *rabbitmqCluster) Copy() (Workload, error) {
	if r.Object == nil {
		return nil, newNilUnderlyingObjectError(r.GetKind())
	}

	return &replicaScaledWorkload{
		replicaScaledResource: &rabbitmqCluster{
			Unstructured: r.DeepCopy(),
		},
	}, nil
}

// Compare compares the workload with another workload and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen // short names are ok for the workflow of this function
func (r *rabbitmqCluster) Compare(workloadCopy Workload) (jsondiff.Patch, error) {
	rswCopy, ok := workloadCopy.(*replicaScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*replicaScaledWorkload)(nil), workloadCopy)
	}

	rCopy, ok := rswCopy.replicaScaledResource.(*rabbitmqCluster)
	if !ok {
		return nil, newExpectTypeGotTypeError((*rabbitmqCluster)(nil), rswCopy.replicaScaledResource)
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
func (r *rabbitmqCluster) Reget(clientsets *Clientsets, ctx context.Context) error {
	fresh := &unstructured.Unstructured{}
	setGroupVersionKindIfEmpty(fresh, rabbitmqClusterGVK)

	err := clientsets.Client.Get(ctx, ctrlclient.ObjectKey{Namespace: r.GetNamespace(), Name: r.GetName()}, fresh)
	if err != nil {
		return fmt.Errorf("failed to get %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	r.Unstructured = fresh

	return nil
}

// Update updates the resource with all changes made to it.
func (r *rabbitmqCluster) Update(clientsets *Clientsets, ctx context.Context) error {
	err := clientsets.Client.Update(ctx, r.Unstructured)
	if err != nil {
		return fmt.Errorf("failed to update %s %s/%s: %w", r.GetKind(), r.GetNamespace(), r.GetName(), err)
	}

	return nil
}
