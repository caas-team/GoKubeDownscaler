//nolint:dupl // necessary to handle different workload types separately
package scalable

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	serviceKind               = "Service"
	AWSLoadBalancerAnnotation = "service.beta.kubernetes.io/aws-load-balancer-type"
)

// getServices is the getResourceFunc for services.
func getServices(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	services, err := clientsets.Kubernetes.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get services: %w", err)
	}

	results := make([]Workload, 0, len(services.Items))
	for i := range services.Items {
		setGroupVersionKindIfEmpty(&services.Items[i], corev1.SchemeGroupVersion.WithKind(serviceKind))
		results = append(results, &valueScaledWorkload{&service{&services.Items[i]}})
	}

	return results, nil
}

// getAWSELBServices is the getResourceFunc for AWS ELB services.
func getAWSELBServices(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	services, err := clientsets.Kubernetes.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get services: %w", err)
	}

	results := make([]Workload, 0, len(services.Items))
	for i := range services.Items {
		svc := &services.Items[i]

		if val, ok := svc.Annotations[AWSLoadBalancerAnnotation]; !ok || !strings.EqualFold(val, "nlb") {
			setGroupVersionKindIfEmpty(&services.Items[i], corev1.SchemeGroupVersion.WithKind(serviceKind))

			results = append(results, &valueScaledWorkload{&service{svc}})
		}
	}

	return results, nil
}

// getAWSNLBServices is the getResourceFunc for AWS NLB services.
func getAWSNLBServices(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	services, err := clientsets.Kubernetes.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get services: %w", err)
	}

	results := make([]Workload, 0, len(services.Items))
	for i := range services.Items {
		svc := &services.Items[i]

		if val, ok := svc.Annotations[AWSLoadBalancerAnnotation]; ok && strings.EqualFold(val, "nlb") {
			setGroupVersionKindIfEmpty(&services.Items[i], corev1.SchemeGroupVersion.WithKind(serviceKind))

			results = append(results, &valueScaledWorkload{&service{svc}})
		}
	}

	return results, nil
}

// parseServiceFromBytes parses the admission review and returns the service wrapped in a Workload.
func parseServiceFromBytes(rawObject []byte) (Workload, error) {
	var svc corev1.Service
	if err := json.Unmarshal(rawObject, &svc); err != nil {
		return nil, fmt.Errorf("failed to decode Service: %w", err)
	}

	setGroupVersionKindIfEmpty(&svc, corev1.SchemeGroupVersion.WithKind(serviceKind))

	return &valueScaledWorkload{&service{&svc}}, nil
}

// service is a wrapper for service.corev1 to implement the Workload interface.
type service struct {
	*corev1.Service
}

// setValue sets the value on the resource. Changes won't be made on Kubernetes until update() is called.
func (s *service) setValue(value values.Replicas) error {
	// setValue mainly targets LoadBalancer or ClusterIP
	// NodePort and ExternalName are only set to restore Services which earlier versions switched to ClusterIP
	switch serviceType := corev1.ServiceType(value.String()); serviceType {
	case corev1.ServiceTypeClusterIP, corev1.ServiceTypeLoadBalancer, corev1.ServiceTypeNodePort, corev1.ServiceTypeExternalName:
		s.Spec.Type = serviceType

		return nil
	default:
		return newUnexpectedOriginalReplicasError("ClusterIP, LoadBalancer, NodePort or ExternalName", value)
	}
}

// getValue gets the current value of the resource and the value used for downscaling,
//
//nolint:nonamedreturns //required to better understand the function
func (s *service) getValue() (currentValue, downscalingValue values.Replicas, err error) {
	currentValue = values.StringReplicas(s.Spec.Type)

	// only LoadBalancer Services are downscaled, the others already are at their downscaled state
	if s.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return currentValue, currentValue, nil
	}

	downscalingValue = values.StringReplicas(corev1.ServiceTypeClusterIP)

	return currentValue, downscalingValue, nil
}

// LogUpscaleSuccessful logs the ServiceType transition for an upscale.
func (s *service) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled up", "serviceType", s, summary, dryRun, logger)
}

// LogDownscaleSuccessful logs the ServiceType transition for a downscale.
func (s *service) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled down", "serviceType", s, summary, dryRun, logger)
}

// getSavedResourcesRequests gets the amount of resources that are requested to be saved by downscaling this resource.
func (s *service) getSavedResourcesRequests() *metrics.SavedResources {
	return metrics.NewSavedResources(0, 0)
}

// Reget regets the resource from the Kubernetes API.
func (s *service) Reget(clientsets *Clientsets, ctx context.Context) error {
	var err error

	s.Service, err = clientsets.Kubernetes.CoreV1().Services(s.Namespace).Get(ctx, s.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get service: %w", err)
	}

	setGroupVersionKindIfEmpty(s.Service, corev1.SchemeGroupVersion.WithKind(serviceKind))

	return nil
}

// Update updates the resource with all changes made to it. It should only be called once on a resource.
func (s *service) Update(clientsets *Clientsets, ctx context.Context) error {
	_, err := clientsets.Kubernetes.CoreV1().Services(s.Namespace).Update(ctx, s.Service, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update service: %w", err)
	}

	return nil
}

// Copy creates a deep copy of the given Workload, which is expected to be a service.
func (s *service) Copy() (Workload, error) {
	if s.Service == nil {
		return nil, newNilUnderlyingObjectError(s.Kind)
	}

	copied := s.DeepCopy()

	return &valueScaledWorkload{&service{Service: copied}}, nil
}

// GenerateJSONDiff compares two service resources and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen //required for interface-based workflow
func (s *service) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	vsw, ok := workloadCopy.(*valueScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*valueScaledWorkload)(nil), workloadCopy)
	}

	svcCopy, ok := vsw.valueScaledResource.(*service)
	if !ok {
		return nil, newExpectTypeGotTypeError((*service)(nil), vsw.valueScaledResource)
	}

	if s.Service == nil || svcCopy.Service == nil {
		return nil, newNilUnderlyingObjectError(s.Kind)
	}

	diff, err := jsondiff.Compare(s.Service, svcCopy.Service)
	if err != nil {
		return nil, fmt.Errorf("failed to compare service: %w", err)
	}

	return diff, nil
}

// GeneratePatchDiff generates a server-side apply patch containing basic metadata and modified fields.
//
//nolint:varnamelen //required for interface-based workflow
func (s *service) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	vswCopy, ok := workloadCopy.(*valueScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*valueScaledWorkload)(nil), workloadCopy)
	}

	svcCopy, ok := vswCopy.valueScaledResource.(*service)
	if !ok {
		return nil, newExpectTypeGotTypeError((*service)(nil), vswCopy.valueScaledResource)
	}

	if s.Service == nil || svcCopy.Service == nil {
		return nil, newNilUnderlyingObjectError(s.Kind)
	}

	return generateServerSideApplyPatch(s.Service, svcCopy.Service)
}

// Patch applies the patch to the Service, optionally managing field ownership.
func (s *service) Patch(
	clientsets *Clientsets,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	if s.Service == nil {
		return newNilUnderlyingObjectError(s.Kind)
	}

	options := patchOptions(manageFields)

	patchedService, err := clientsets.Kubernetes.CoreV1().Services(s.Namespace).Patch(
		ctx,
		s.Name,
		patchType,
		patchData,
		options,
	)
	if err != nil {
		return fmt.Errorf("failed to patch service: %w", err)
	}

	if !manageFields {
		clearPatch, err := clearManagedFieldsPatch(patchedService.ManagedFields)
		if err != nil {
			return fmt.Errorf("failed to create service managed fields clear patch: %w", err)
		}

		_, err = clientsets.Kubernetes.CoreV1().Services(s.Namespace).Patch(
			ctx,
			s.Name,
			types.MergePatchType,
			clearPatch,
			metav1.PatchOptions{},
		)
		if err != nil {
			return fmt.Errorf("failed to clear service managed fields: %w", err)
		}
	}

	return nil
}
