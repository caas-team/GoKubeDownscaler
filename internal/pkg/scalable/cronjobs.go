//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	batch "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const cronJobKind = "CronJob"

// getCronJobs is the getResourceFunc for CronJobs.
func getCronJobs(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	cronjobs, err := clientsets.Kubernetes.BatchV1().CronJobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get cronjobs: %w", err)
	}

	results := make([]Workload, 0, len(cronjobs.Items))
	for i := range cronjobs.Items {
		setGroupVersionKindIfEmpty(&cronjobs.Items[i], batch.SchemeGroupVersion.WithKind(cronJobKind))
		results = append(results, &suspendScaledWorkload{&cronJob{&cronjobs.Items[i]}})
	}

	return results, nil
}

// parseCronJobFromBytes parses the admission review and returns the cronjob wrapped in a Workload.
func parseCronJobFromBytes(rawObject []byte) (Workload, error) {
	var cj batch.CronJob
	if err := json.Unmarshal(rawObject, &cj); err != nil {
		return nil, fmt.Errorf("failed to decode cronjob: %w", err)
	}

	return &suspendScaledWorkload{&cronJob{&cj}}, nil
}

// cronJob is a wrapper for cronjob.v1.batch to implement the suspendScaledResource interface.
type cronJob struct {
	*batch.CronJob
}

func (c *cronJob) GetChildren(ctx context.Context, clientsets *Clientsets) ([]Workload, error) {
	activeJobs := c.Status.Active

	var waitGroup sync.WaitGroup

	var mutex sync.Mutex

	errChannel := make(chan error, len(activeJobs))
	results := make([]Workload, 0, len(activeJobs))

	for _, activeJob := range activeJobs {
		waitGroup.Add(1)

		go func(activeJob v1.ObjectReference) {
			defer waitGroup.Done()

			singleJob, err := clientsets.Kubernetes.BatchV1().Jobs(c.Namespace).Get(ctx, activeJob.Name, metav1.GetOptions{})
			if err != nil {
				errChannel <- fmt.Errorf("failed to get job %s: %w", activeJob.Name, err)
				return
			}

			setGroupVersionKindIfEmpty(singleJob, batch.SchemeGroupVersion.WithKind(jobKind))

			mutex.Lock()

			results = append(results, &suspendScaledWorkload{&job{singleJob}})

			mutex.Unlock()
		}(activeJob)
	}

	waitGroup.Wait()
	close(errChannel)

	allErrors := make([]error, 0, len(errChannel))
	for err := range errChannel {
		allErrors = append(allErrors, err)
	}

	if len(allErrors) > 0 {
		return nil, errors.Join(allErrors...)
	}

	return results, nil
}

// Reget regets the resource from the Kubernetes API.
func (c *cronJob) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	c.CronJob, err = clientsets.Kubernetes.BatchV1().CronJobs(c.Namespace).Get(ctx, c.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get cronjob: %w", err)
	}

	setGroupVersionKindIfEmpty(c.CronJob, batch.SchemeGroupVersion.WithKind(cronJobKind))

	return nil
}

// getSavedResourcesRequests calculates the total saved resources requests when downscaling the CronJob.
//

func (c *cronJob) getSavedResourcesRequests() *metrics.SavedResources {
	var totalSavedCPU, totalSavedMemory float64

	for i := range c.Spec.JobTemplate.Spec.Template.Spec.Containers {
		container := &c.Spec.JobTemplate.Spec.Template.Spec.Containers[i]
		if container.Resources.Requests != nil {
			totalSavedCPU += container.Resources.Requests.Cpu().AsApproximateFloat64()
			totalSavedMemory += container.Resources.Requests.Memory().AsApproximateFloat64()
		}
	}

	parallelism := derefInt32(c.Spec.JobTemplate.Spec.Parallelism, 1)

	totalSavedCPU *= float64(parallelism)
	totalSavedMemory *= float64(parallelism)

	return metrics.NewSavedResources(totalSavedCPU, totalSavedMemory)
}

//nolint:nonamedreturns // named returns distinguish the current and target states.
func (c *cronJob) getSuspend() (currentValue, targetDownscaleState values.Replicas) {
	current := false
	if c.Spec.Suspend != nil {
		current = *c.Spec.Suspend
	}

	currentValue = values.BooleanReplicas(current)
	targetDownscaleState = values.BooleanReplicas(true)

	return currentValue, targetDownscaleState
}

// logUpscaleSuccessful logs the suspend transition for an upscale.
func (c *cronJob) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("unsuspended", "suspend", c, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the suspend transition for a downscale.
func (c *cronJob) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("suspended", "suspend", c, summary, dryRun, logger)
}

// setSuspend sets the value of the suspend field on the cronJob.
func (c *cronJob) setSuspend(suspend bool) {
	c.Spec.Suspend = &suspend
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (c *cronJob) Update(clientsets *Clientsets, ctx context.Context) error {
	_, err := clientsets.Kubernetes.BatchV1().CronJobs(c.Namespace).Update(ctx, c.CronJob, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update cronjob: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the given Workload, which is expected to be a suspendScaledWorkload wrapping a cronJob.
func (c *cronJob) Copy() (Workload, error) {
	if c.CronJob == nil {
		return nil, newNilUnderlyingObjectError(c.Kind)
	}

	copied := c.DeepCopy()

	return &suspendScaledWorkload{
		suspendScaledResource: &cronJob{
			CronJob: copied,
		},
	}, nil
}

// GenerateJSONDiff compares two cronJob resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen //required for interface-based workflow
func (c *cronJob) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	cjCopy, ok := sswCopy.suspendScaledResource.(*cronJob)
	if !ok {
		return nil, newExpectTypeGotTypeError((*cronJob)(nil), sswCopy.suspendScaledResource)
	}

	if c.CronJob == nil || cjCopy.CronJob == nil {
		return nil, newNilUnderlyingObjectError(c.Kind)
	}

	diff, err := jsondiff.Compare(c.CronJob, cjCopy.CronJob)
	if err != nil {
		return nil, fmt.Errorf("failed to compare cronJobs: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen //required for interface-based workflow
func (c *cronJob) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	sswCopy, ok := workloadCopy.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workloadCopy)
	}

	cjCopy, ok := sswCopy.suspendScaledResource.(*cronJob)
	if !ok {
		return nil, newExpectTypeGotTypeError((*cronJob)(nil), sswCopy.suspendScaledResource)
	}

	if c.CronJob == nil || cjCopy.CronJob == nil {
		return nil, newNilUnderlyingObjectError(c.Kind)
	}

	return generateServerSideApplyPatch(c.CronJob, cjCopy.CronJob)
}

// Patch applies the patch to the CronJob, optionally managing field ownership.
func (c *cronJob) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if c.CronJob == nil {
		return newNilUnderlyingObjectError(c.Kind)
	}

	options := patchOptions(manageFields)

	_, err := clientsets.Kubernetes.BatchV1().CronJobs(c.Namespace).Patch(
		ctx,
		c.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch cronjob: %w", err)
	}

	return nil
}
