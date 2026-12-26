//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	kruisev1beta1 "github.com/openkruise/kruise/apis/apps/v1beta1"
	"github.com/wI2L/jsondiff"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const broadcastJobKind = "BroadcastJob"

// getBroadcastJobs is the getResourceFunc for BroadcastJobs.
func getBroadcastJobs(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	broadcastJobs, err := clientsets.Kruise.AppsV1beta1().BroadcastJobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get broadcastjobs: %w", err)
	}

	results := make([]Workload, 0, len(broadcastJobs.Items))
	for i := range broadcastJobs.Items {
		setGroupVersionKindIfEmpty(&broadcastJobs.Items[i], kruisev1beta1.SchemeGroupVersion.WithKind("BroadcastJob"))
		results = append(results, &suspendScaledWorkload{&broadcastJob{&broadcastJobs.Items[i]}})
	}

	return results, nil
}

// parseBroadcastJobFromBytes parses the admission review and returns the broadcastjob.
func parseBroadcastJobFromBytes(rawObject []byte) (Workload, error) {
	var bj kruisev1beta1.BroadcastJob
	if err := json.Unmarshal(rawObject, &bj); err != nil {
		return nil, fmt.Errorf("failed to decode broadcastjob: %w", err)
	}

	return &suspendScaledWorkload{&broadcastJob{&bj}}, nil
}

// broadcastJob is a wrapper for broadcastjob.v1alpha1.apps.kruise.io to implement the suspendScaledResource interface.
type broadcastJob struct {
	*kruisev1beta1.BroadcastJob
}

//nolint:nonamedreturns // named returns distinguish the current and target states.
func (b *broadcastJob) getSuspend() (currentValue, targetDownscaleState values.Replicas) {
	currentValue = values.BooleanReplicas(b.Spec.Paused)
	targetDownscaleState = values.BooleanReplicas(true)

	return currentValue, targetDownscaleState
}

// logUpscaleSuccessful logs the paused transition for an upscale.
func (b *broadcastJob) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("unsuspended", "paused", b, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the paused transition for a downscale.
func (b *broadcastJob) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("suspended", "paused", b, summary, dryRun, logger)
}

// setSuspend sets the value of the paused field on the BroadcastJob.
func (b *broadcastJob) setSuspend(suspend bool) {
	b.Spec.Paused = suspend
}

// Reget regets the resource from the Kubernetes API.
func (b *broadcastJob) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	b.BroadcastJob, err = clientsets.Kruise.AppsV1beta1().BroadcastJobs(b.Namespace).Get(ctx, b.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get broadcastjob: %w", err)
	}

	return nil
}

// getSavedResourcesRequests calculates the total saved resources requests when downscaling the BroadcastJob.
func (b *broadcastJob) getSavedResourcesRequests() *metrics.SavedResources {
	var totalSavedCPU, totalSavedMemory float64

	for i := range b.Spec.Template.Spec.Containers {
		container := &b.Spec.Template.Spec.Containers[i]
		if container.Resources.Requests != nil {
			totalSavedCPU += container.Resources.Requests.Cpu().AsApproximateFloat64()
			totalSavedMemory += container.Resources.Requests.Memory().AsApproximateFloat64()
		}
	}

	parallelism := broadcastJobParallelism(b.Spec.Parallelism, b.Status.Desired)
	totalSavedCPU *= float64(parallelism)
	totalSavedMemory *= float64(parallelism)

	return metrics.NewSavedResources(totalSavedCPU, totalSavedMemory)
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (b *broadcastJob) Update(clientsets *Clientsets, ctx context.Context) error {
	_, err := clientsets.Kruise.AppsV1beta1().BroadcastJobs(b.Namespace).Update(ctx, b.BroadcastJob, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update broadcastjob: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the given Workload, which is expected to be a suspendScaledWorkload wrapping a broadcastJob.
func (b *broadcastJob) Copy() (Workload, error) {
	if b.BroadcastJob == nil {
		return nil, newNilUnderlyingObjectError(b.Kind)
	}

	copied := b.DeepCopy()

	return &suspendScaledWorkload{
		suspendScaledResource: &broadcastJob{BroadcastJob: copied},
	}, nil
}

// GenerateJSONDiff compares two broadcastJob resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen //required for interface-based workflow
func (b *broadcastJob) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	bjCopy, ok := sswCopy.suspendScaledResource.(*broadcastJob)
	if !ok {
		return nil, newExpectTypeGotTypeError((*broadcastJob)(nil), sswCopy.suspendScaledResource)
	}

	if b.BroadcastJob == nil || bjCopy.BroadcastJob == nil {
		return nil, newNilUnderlyingObjectError(b.Kind)
	}

	diff, err := jsondiff.Compare(b.BroadcastJob, bjCopy.BroadcastJob)
	if err != nil {
		return nil, fmt.Errorf("failed to compare broadcastjobs: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen //required for interface-based workflow
func (b *broadcastJob) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	bjCopy, ok := sswCopy.suspendScaledResource.(*broadcastJob)
	if !ok {
		return nil, newExpectTypeGotTypeError((*broadcastJob)(nil), sswCopy.suspendScaledResource)
	}

	if b.BroadcastJob == nil || bjCopy.BroadcastJob == nil {
		return nil, newNilUnderlyingObjectError(b.Kind)
	}

	return generateServerSideApplyPatch(b.BroadcastJob, bjCopy.BroadcastJob)
}

// Patch applies the patch to the BroadcastJob, optionally managing field ownership.
func (b *broadcastJob) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if b.BroadcastJob == nil {
		return newNilUnderlyingObjectError(b.Kind)
	}

	options := patchOptions(manageFields)

	_, err := clientsets.Kruise.AppsV1beta1().BroadcastJobs(b.Namespace).Patch(
		ctx,
		b.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch broadcastjob: %w", err)
	}

	return nil
}
