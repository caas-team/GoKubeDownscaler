//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/wI2L/jsondiff"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	scaledObjectKind             = "ScaledObject"
	annotationKedaPausedReplicas = "autoscaling.keda.sh/paused-replicas"
)

// getScaledObjects is the getResourceFunc for Keda ScaledObjects.
func getScaledObjects(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	scaledobjects, err := clientsets.Keda.KedaV1alpha1().ScaledObjects(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get scaledobjects: %w", err)
	}

	results := make([]Workload, 0, len(scaledobjects.Items))
	for i := range scaledobjects.Items {
		setGroupVersionKindIfEmpty(&scaledobjects.Items[i], kedav1alpha1.SchemeGroupVersion.WithKind(scaledObjectKind))
		results = append(results, &replicaScaledWorkload{&scaledObject{&scaledobjects.Items[i]}})
	}

	return results, nil
}

// parseScaledObjectFromBytes parses the admission review and returns the scaledObject.
func parseScaledObjectFromBytes(rawObject []byte) (Workload, error) {
	var so kedav1alpha1.ScaledObject
	if err := json.Unmarshal(rawObject, &so); err != nil {
		return nil, fmt.Errorf("failed to decode Deployment: %w", err)
	}

	return &replicaScaledWorkload{&scaledObject{&so}}, nil
}

// scaledObject is a wrapper for scaledobject.v1alpha1.keda.sh to implement the replicaScaledResource interface.
type scaledObject struct {
	*kedav1alpha1.ScaledObject
}

// setReplicas sets the pausedReplicas annotation to the specified replicas. Changes won't be made on Kubernetes until update() is called.
func (s *scaledObject) setReplicas(replicas int32) error {
	if replicas == util.Undefined { // pausedAnnotation was not defined before workload was downscaled
		delete(s.Annotations, annotationKedaPausedReplicas)
		return nil
	}

	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}

	s.Annotations[annotationKedaPausedReplicas] = strconv.Itoa(int(replicas))

	return nil
}

// getReplicas gets the current value of the pausedReplicas annotation.
func (s *scaledObject) getReplicas() (values.Replicas, error) {
	pausedReplicasAnnotation, ok := s.Annotations[annotationKedaPausedReplicas]

	if !ok {
		return values.AbsoluteReplicas(util.Undefined), nil
	}

	pausedReplicas, err := strconv.ParseInt(pausedReplicasAnnotation, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid value for annotation %q: %w", annotationKedaPausedReplicas, err)
	}

	// #nosec G115
	return values.AbsoluteReplicas(int32(pausedReplicas)), nil
}

// Reget regets the resource from the Kubernetes API.
func (s *scaledObject) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	s.ScaledObject, err = clientsets.Keda.KedaV1alpha1().ScaledObjects(s.Namespace).Get(ctx, s.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get scaledObject: %w", err)
	}

	setGroupVersionKindIfEmpty(s.ScaledObject, kedav1alpha1.SchemeGroupVersion.WithKind(scaledObjectKind))

	return nil
}

// getSavedResourcesRequests returns the total saved CPU and memory requests for the scaled object.
//

func (s *scaledObject) getSavedResourcesRequests(_ int32) *metrics.SavedResources {
	return metrics.NewSavedResources(0, 0)
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (s *scaledObject) Update(clientsets *Clientsets, ctx context.Context) error {
	_, err := clientsets.Keda.KedaV1alpha1().ScaledObjects(s.Namespace).Update(ctx, s.ScaledObject, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update scaledObject: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the given Workload, which is expected to be a replicaScaledWorkload wrapping a scaledObject.
func (s *scaledObject) Copy() (Workload, error) {
	if s.ScaledObject == nil {
		return nil, newNilUnderlyingObjectError(s.Kind)
	}

	copied := s.DeepCopy()

	return &replicaScaledWorkload{
		replicaScaledResource: &scaledObject{
			ScaledObject: copied,
		},
	}, nil
}

// GenerateJSONDiff compares two scaledObject resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen, dupl //required for interface-based workflow
func (s *scaledObject) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	rswCopy, ok := workloadCopy.(*replicaScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*replicaScaledWorkload)(nil), workloadCopy)
	}

	soCopy, ok := rswCopy.replicaScaledResource.(*scaledObject)
	if !ok {
		return nil, newExpectTypeGotTypeError((*scaledObject)(nil), rswCopy.replicaScaledResource)
	}

	if s.ScaledObject == nil || soCopy.ScaledObject == nil {
		return nil, newNilUnderlyingObjectError(s.Kind)
	}

	diff, err := jsondiff.Compare(s.ScaledObject, soCopy.ScaledObject)
	if err != nil {
		return nil, fmt.Errorf("failed to compare scaledObjects: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen // required for interface-based workflow
func (s *scaledObject) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	rswCopy, ok := workloadCopy.(*replicaScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*replicaScaledWorkload)(nil), workloadCopy)
	}

	soCopy, ok := rswCopy.replicaScaledResource.(*scaledObject)
	if !ok {
		return nil, newExpectTypeGotTypeError((*scaledObject)(nil), rswCopy.replicaScaledResource)
	}

	if s.ScaledObject == nil || soCopy.ScaledObject == nil {
		return nil, newNilUnderlyingObjectError(scaledObjectKind)
	}

	return generateServerSideApplyPatch(s.ScaledObject, soCopy.ScaledObject)
}

// Patch applies the patch to the ScaledObject, optionally managing field ownership.
func (s *scaledObject) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if s.ScaledObject == nil {
		return newNilUnderlyingObjectError(s.Kind)
	}

	options := patchOptions(manageFields)

	_, err := clientsets.Keda.KedaV1alpha1().ScaledObjects(s.Namespace).Patch(
		ctx,
		s.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch scaledobject: %w", err)
	}

	return nil
}
