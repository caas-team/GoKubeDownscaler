//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"

	argov1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const rolloutKind = "Rollout"

// getRollouts is the getResourceFunc for Argo Rollouts.
func getRollouts(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	rollouts, err := clientsets.Argo.ArgoprojV1alpha1().Rollouts(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get rollouts: %w", err)
	}

	results := make([]Workload, 0, len(rollouts.Items))
	for i := range rollouts.Items {
		setGroupVersionKindIfEmpty(&rollouts.Items[i], argov1alpha1.SchemeGroupVersion.WithKind(rolloutKind))
		results = append(results, &replicaScaledWorkload{&rollout{&rollouts.Items[i]}})
	}

	return results, nil
}

// parseRolloutFromBytes parses the admission review and returns the rollout.
func parseRolloutFromBytes(rawObject []byte) (Workload, error) {
	var roll argov1alpha1.Rollout
	if err := json.Unmarshal(rawObject, &roll); err != nil {
		return nil, fmt.Errorf("failed to decode Deployment: %w", err)
	}

	return &replicaScaledWorkload{&rollout{&roll}}, nil
}

// rollout is a wrapper for rollout.v1alpha1.argoproj.io to implement the replicaScaledResource interface.
type rollout struct {
	*argov1alpha1.Rollout
}

// setReplicas sets the amount of replicas on the resource. Changes won't be made on Kubernetes until update() is called.
func (r *rollout) setReplicas(replicas int32) error {
	r.Spec.Replicas = &replicas
	return nil
}

// getReplicas gets the current amount of replicas of the resource.
func (r *rollout) getReplicas() (values.Replicas, error) {
	replicas := r.Spec.Replicas
	if replicas == nil {
		return nil, newNoReplicasError(r.Kind, r.Name)
	}

	return values.AbsoluteReplicas(*replicas), nil
}

// Reget regets the resource from the Kubernetes API.
func (r *rollout) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	r.Rollout, err = clientsets.Argo.ArgoprojV1alpha1().Rollouts(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get rollout: %w", err)
	}

	setGroupVersionKindIfEmpty(r.Rollout, argov1alpha1.SchemeGroupVersion.WithKind(rolloutKind))

	return nil
}

// getSavedResourcesRequests calculates the total saved resources requests when downscaling the Rollout.
//

func (r *rollout) getSavedResourcesRequests(diffReplicas int32) *metrics.SavedResources {
	var totalSavedCPU, totalSavedMemory float64

	for i := range r.Spec.Template.Spec.Containers {
		container := &r.Spec.Template.Spec.Containers[i]
		if container.Resources.Requests != nil {
			totalSavedCPU += container.Resources.Requests.Cpu().AsApproximateFloat64()
			totalSavedMemory += container.Resources.Requests.Memory().AsApproximateFloat64()
		}
	}

	totalSavedCPU *= float64(diffReplicas)
	totalSavedMemory *= float64(diffReplicas)

	return metrics.NewSavedResources(totalSavedCPU, totalSavedMemory)
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (r *rollout) Update(clientsets *Clientsets, ctx context.Context) error {
	// when .spec.workloadRef is set, the rollout controller will overwrite the template with the referenced workload's template,
	// so we need to set .spec.templateResolvedFromRef to true to prevent that.
	// see https://argoproj.github.io/argo-rollouts/features/specification/
	if r.Spec.WorkloadRef != nil {
		r.Spec.TemplateResolvedFromRef = true
	}

	_, err := clientsets.Argo.ArgoprojV1alpha1().Rollouts(r.Namespace).Update(ctx, r.Rollout, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update rollout: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the given Workload, which is expected to be a replicaScaledWorkload wrapping a rollout.
func (r *rollout) Copy() (Workload, error) {
	if r.Rollout == nil {
		return nil, newNilUnderlyingObjectError(r.Kind)
	}

	copied := r.DeepCopy()

	return &replicaScaledWorkload{
		replicaScaledResource: &rollout{
			Rollout: copied,
		},
	}, nil
}

// GenerateJSONDiff compares two rollout resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen //required for interface-based workflow
func (r *rollout) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	rswCopy, ok := workloadCopy.(*replicaScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*replicaScaledWorkload)(nil), workloadCopy)
	}

	rollCopy, ok := rswCopy.replicaScaledResource.(*rollout)
	if !ok {
		return nil, newExpectTypeGotTypeError((*rollout)(nil), rswCopy.replicaScaledResource)
	}

	if r.Rollout == nil || rollCopy.Rollout == nil {
		return nil, newNilUnderlyingObjectError(r.Kind)
	}

	diff, err := jsondiff.Compare(r.Rollout, rollCopy.Rollout)
	if err != nil {
		return nil, fmt.Errorf("failed to compare rollouts: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen //required for interface-based workflow
func (r *rollout) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	rswCopy, ok := workloadCopy.(*replicaScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*replicaScaledWorkload)(nil), workloadCopy)
	}

	rollCopy, ok := rswCopy.replicaScaledResource.(*rollout)
	if !ok {
		return nil, newExpectTypeGotTypeError((*rollout)(nil), rswCopy.replicaScaledResource)
	}

	if r.Rollout == nil || rollCopy.Rollout == nil {
		return nil, newNilUnderlyingObjectError(r.Kind)
	}

	return generateServerSideApplyPatch(r.Rollout, rollCopy.Rollout)
}

// Patch applies the patch to the Rollout, optionally managing field ownership.
func (r *rollout) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if r.Rollout == nil {
		return newNilUnderlyingObjectError(r.Kind)
	}

	options := patchOptions(manageFields)

	patchedRollout, err := clientsets.Argo.ArgoprojV1alpha1().Rollouts(r.Namespace).Patch(
		ctx,
		r.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch rollout: %w", err)
	}

	if !manageFields {
		clearPatch, err := clearManagedFieldsPatch(patchedRollout.ManagedFields)
		if err != nil {
			return fmt.Errorf("failed to create rollout managed fields clear patch: %w", err)
		}

		_, err = clientsets.Argo.ArgoprojV1alpha1().Rollouts(r.Namespace).Patch(
			ctx,
			r.Name,
			types.MergePatchType,
			clearPatch,
			metav1.PatchOptions{},
		)
		if err != nil {
			return fmt.Errorf("failed to clear rollout managed fields: %w", err)
		}
	}

	return nil
}
