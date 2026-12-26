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
	batch "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const jobKind = "Job"

// getDeployments is the getResourceFunc for Jobs.
func getJobs(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	jobs, err := clientsets.Kubernetes.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get jobs: %w", err)
	}

	results := make([]Workload, 0, len(jobs.Items))
	for i := range jobs.Items {
		setGroupVersionKindIfEmpty(&jobs.Items[i], batch.SchemeGroupVersion.WithKind(jobKind))
		results = append(results, &suspendScaledWorkload{&job{&jobs.Items[i]}})
	}

	return results, nil
}

// parseCronJobFromBytes parses the admission review and returns the cronjob.
func parseJobFromBytes(rawObject []byte) (Workload, error) {
	var j batch.Job
	if err := json.Unmarshal(rawObject, &j); err != nil {
		return nil, fmt.Errorf("failed to decode job: %w", err)
	}

	return &suspendScaledWorkload{&job{&j}}, nil
}

// job is a wrapper for job.v1.batch to implement the suspendScaledResource interface.
type job struct {
	*batch.Job
}

//nolint:nonamedreturns // named returns distinguish the current and target states.
func (j *job) getSuspend() (currentValue, targetDownscaleState values.Replicas) {
	current := false
	if j.Spec.Suspend != nil {
		current = *j.Spec.Suspend
	}

	currentValue = values.BooleanReplicas(current)
	targetDownscaleState = values.BooleanReplicas(true)

	return currentValue, targetDownscaleState
}

// logUpscaleSuccessful logs the suspend transition for an upscale.
func (j *job) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("unsuspended", "suspend", j, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the suspend transition for a downscale.
func (j *job) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("suspended", "suspend", j, summary, dryRun, logger)
}

// setSuspend sets the value of the suspend field on the job.
func (j *job) setSuspend(suspend bool) {
	j.Spec.Suspend = &suspend
}

// Reget regets the resource from the Kubernetes API.
func (j *job) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	j.Job, err = clientsets.Kubernetes.BatchV1().Jobs(j.Namespace).Get(ctx, j.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get job: %w", err)
	}

	setGroupVersionKindIfEmpty(j.Job, batch.SchemeGroupVersion.WithKind(jobKind))

	return nil
}

// getSavedResourcesRequests calculates the total saved resources requests when downscaling the Job.
//

func (j *job) getSavedResourcesRequests() *metrics.SavedResources {
	var totalSavedCPU, totalSavedMemory float64

	for i := range j.Spec.Template.Spec.Containers {
		container := &j.Spec.Template.Spec.Containers[i] // use pointer to avoid copy
		if container.Resources.Requests != nil {
			totalSavedCPU += container.Resources.Requests.Cpu().AsApproximateFloat64()
			totalSavedMemory += container.Resources.Requests.Memory().AsApproximateFloat64()
		}
	}

	parallelism := derefInt32(j.Spec.Parallelism, 1)

	totalSavedCPU *= float64(parallelism)
	totalSavedMemory *= float64(parallelism)

	return metrics.NewSavedResources(totalSavedCPU, totalSavedMemory)
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (j *job) Update(clientsets *Clientsets, ctx context.Context) error {
	_, err := clientsets.Kubernetes.BatchV1().Jobs(j.Namespace).Update(ctx, j.Job, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update job: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the job resource and returns it as a Workload.
func (j *job) Copy() (Workload, error) {
	if j.Job == nil {
		return nil, newNilUnderlyingObjectError(j.Kind)
	}

	copied := j.DeepCopy()

	return &suspendScaledWorkload{
		suspendScaledResource: &job{
			Job: copied,
		},
	}, nil
}

// GenerateJSONDiff compares two Job resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen //required for interface-based workflow
func (j *job) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	jCopy, ok := sswCopy.suspendScaledResource.(*job)
	if !ok {
		return nil, newExpectTypeGotTypeError((*job)(nil), sswCopy.suspendScaledResource)
	}

	if j.Job == nil || jCopy.Job == nil {
		return nil, newNilUnderlyingObjectError(j.Kind)
	}

	diff, err := jsondiff.Compare(j.Job, jCopy.Job)
	if err != nil {
		return nil, fmt.Errorf("failed to compare jobs: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen //required for interface-based workflow
func (j *job) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	jCopy, ok := sswCopy.suspendScaledResource.(*job)
	if !ok {
		return nil, newExpectTypeGotTypeError((*job)(nil), sswCopy.suspendScaledResource)
	}

	if j.Job == nil || jCopy.Job == nil {
		return nil, newNilUnderlyingObjectError(j.Kind)
	}

	return generateServerSideApplyPatch(j.Job, jCopy.Job)
}

// Patch applies the patch to the Job, optionally managing field ownership.
func (j *job) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if j.Job == nil {
		return newNilUnderlyingObjectError(j.Kind)
	}

	options := patchOptions(manageFields)

	patchedJob, err := clientsets.Kubernetes.BatchV1().Jobs(j.Namespace).Patch(
		ctx,
		j.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch job: %w", err)
	}

	if !manageFields {
		clearPatch, err := clearManagedFieldsPatch(patchedJob.ManagedFields)
		if err != nil {
			return fmt.Errorf("failed to create job managed fields clear patch: %w", err)
		}

		_, err = clientsets.Kubernetes.BatchV1().Jobs(j.Namespace).Patch(
			ctx,
			j.Name,
			types.MergePatchType,
			clearPatch,
			metav1.PatchOptions{},
		)
		if err != nil {
			return fmt.Errorf("failed to clear job managed fields: %w", err)
		}
	}

	return nil
}
