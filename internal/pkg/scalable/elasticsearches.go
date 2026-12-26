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

// elasticsearchPauseAnnotation tells the ECK operator to leave the StatefulSets of an Elasticsearch
// alone while it is "true". The operator keeps running and still handles the certificates, services
// and health of that Elasticsearch. Versions before 3.5.0 ignore the annotation.
const (
	elasticsearchPauseAnnotation = "eck.k8s.elastic.co/pause-orchestration"
	elasticsearchPauseValueOn    = "true"
	elasticsearchPauseValueOff   = "false"
)

//nolint:gochecknoglobals // package-level GVK required for unstructured client
var elasticsearchGVK = schema.GroupVersionKind{
	Group: elasticsearchGroup, Version: elasticsearchVersion, Kind: elasticsearchKind,
}

// elasticsearch wraps an unstructured Elasticsearch from the ECK operator, so the operator's API module
// isn't needed.
//
// It scales down by setting the eck.k8s.elastic.co/pause-orchestration annotation. That leaves the pods
// running, so the StatefulSets are scaled as well (see GetChildren).
type elasticsearch struct {
	*unstructured.Unstructured
}

// getElasticsearches is the getResourceFunc for Elasticsearch.
func getElasticsearches(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   elasticsearchGVK.Group,
		Version: elasticsearchGVK.Version,
		Kind:    elasticsearchGVK.Kind + "List",
	})

	if err := clientsets.Client.List(ctx, list, ctrlclient.InNamespace(namespace)); err != nil {
		if apimeta.IsNoMatchError(err) {
			slog.Warn("eck operator CRD not found in cluster, skipping", "kind", elasticsearchGVK.Kind, "error", err)
			return nil, nil
		}

		return nil, fmt.Errorf("failed to get elasticsearches: %w", err)
	}

	results := make([]Workload, 0, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		setGroupVersionKindIfEmpty(&item, elasticsearchGVK)
		results = append(results, &valueScaledWorkload{&elasticsearch{&item}})
	}

	return results, nil
}

// parseElasticsearchFromBytes parses the admission review and returns the elasticsearch wrapped in a Workload.
func parseElasticsearchFromBytes(rawObject []byte) (Workload, error) {
	var u unstructured.Unstructured
	if err := json.Unmarshal(rawObject, &u); err != nil {
		return nil, fmt.Errorf("failed to decode elasticsearch: %w", err)
	}

	return &valueScaledWorkload{&elasticsearch{&u}}, nil
}

// getValue gets the current value of the pause annotation and the target downscale state for it.
// Nothing can fail reading an annotation, so err is always nil.
//
//nolint:nonamedreturns // clarifies which value is current and which is the downscale target
func (e *elasticsearch) getValue() (currentValue, targetDownscaleState values.Replicas, err error) {
	current := e.GetAnnotations()[elasticsearchPauseAnnotation] == elasticsearchPauseValueOn

	return values.BooleanReplicas(current), values.BooleanReplicas(true), nil
}

// setValue sets the pause annotation to "true" or "false". It is never removed, because the
// operator treats a missing annotation the same as "false".
func (e *elasticsearch) setValue(value values.Replicas) error {
	pause, err := value.AsBool()
	if err != nil {
		return fmt.Errorf("failed to convert target value to bool: %w", err)
	}

	annotations := e.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}

	annotations[elasticsearchPauseAnnotation] = elasticsearchPauseValueOff
	if pause {
		annotations[elasticsearchPauseAnnotation] = elasticsearchPauseValueOn
	}

	e.SetAnnotations(annotations)

	return nil
}

// validateDownscaleReplicas refuses every downscale replicas value other than 0.
//
// The StatefulSets are scaled to the same number, and the operator leaves them alone at that point. It
// wouldn't move the data off the nodes that are removed, so only a full stop is safe.
func (e *elasticsearch) validateDownscaleReplicas(downscaleReplicas values.Replicas) error {
	replicas, err := downscaleReplicas.AsInt32()
	if err != nil || replicas != 0 {
		return newScalingRefusedError(e.GetKind(), e.GetNamespace(), e.GetName(),
			fmt.Sprintf("it can only be scaled down to 0 replicas, not to %s", downscaleReplicas))
	}

	return nil
}

// GetChildren returns the StatefulSets the operator created for this Elasticsearch, one for each
// entry in spec.nodeSets.
func (e *elasticsearch) GetChildren(ctx context.Context, clientsets *Clientsets) ([]Workload, error) {
	list, err := clientsets.Kubernetes.AppsV1().StatefulSets(e.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list statefulsets for elasticsearch %s/%s: %w", e.GetNamespace(), e.GetName(), err)
	}

	results := make([]Workload, 0, 1)

	for i := range list.Items {
		sts := &list.Items[i]
		if !e.owns(sts) {
			continue
		}

		setGroupVersionKindIfEmpty(sts, appsv1.SchemeGroupVersion.WithKind(statefulSetKind))
		results = append(results, &replicaScaledWorkload{&elasticsearchStatefulSet{&statefulSet{sts}}})
	}

	return results, nil
}

// elasticsearchStatefulSet is a StatefulSet the operator created for an Elasticsearch.
type elasticsearchStatefulSet struct {
	*statefulSet
}

// getUpscaleReplicas returns the original replicas, or the current ones if there are more.
//
// If someone raised the count while the Elasticsearch was scaled down, the operator can set the new count
// first. Going back to the old one would leave nodes missing, because the operator only updates a
// StatefulSet again when its template changes.
func (e *elasticsearchStatefulSet) getUpscaleReplicas(originalReplicas int32, _ *slog.Logger) (int32, error) {
	currentReplicas, err := e.getReplicas()
	if err != nil {
		return 0, err
	}

	current, err := currentReplicas.AsInt32()
	if err != nil {
		return 0, fmt.Errorf("failed to convert current replicas to int32: %w", err)
	}

	return max(originalReplicas, current), nil
}

// owns reports whether obj is controlled by this Elasticsearch, matched via its controlling owner reference.
func (e *elasticsearch) owns(obj metav1.Object) bool {
	for _, owner := range obj.GetOwnerReferences() {
		if owner.Controller == nil || !*owner.Controller {
			continue
		}

		if owner.Kind == elasticsearchKind && owner.Name == e.GetName() {
			return true
		}
	}

	return false
}

// MustScaleChildren reports that the StatefulSets must always be scaled alongside the Elasticsearch,
// regardless of the scale-children scope setting (see GetChildren).
func (e *elasticsearch) MustScaleChildren() bool {
	return true
}

// logUpscaleSuccessful logs the pause annotation transition for an upscale.
func (e *elasticsearch) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled up", "pause-orchestration", e, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the pause annotation transition for a downscale.
func (e *elasticsearch) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("scaled down", "pause-orchestration", e, summary, dryRun, logger)
}

// getSavedResourcesRequests returns zero, since the savings are counted on the StatefulSets.
func (e *elasticsearch) getSavedResourcesRequests() *metrics.SavedResources {
	return metrics.NewSavedResources(0, 0)
}

// Copy creates a deep copy of the workload.
func (e *elasticsearch) Copy() (Workload, error) {
	if e.Object == nil {
		return nil, newNilUnderlyingObjectError(e.GetKind())
	}

	return &valueScaledWorkload{
		valueScaledResource: &elasticsearch{
			Unstructured: e.DeepCopy(),
		},
	}, nil
}

// Compare compares the workload with another workload and returns the differences as a jsondiff.Patch.
//
//nolint:varnamelen // short names are ok for the workflow of this function
func (e *elasticsearch) Compare(workloadCopy Workload) (jsondiff.Patch, error) {
	vswCopy, ok := workloadCopy.(*valueScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*valueScaledWorkload)(nil), workloadCopy)
	}

	eCopy, ok := vswCopy.valueScaledResource.(*elasticsearch)
	if !ok {
		return nil, newExpectTypeGotTypeError((*elasticsearch)(nil), vswCopy.valueScaledResource)
	}

	if e.Object == nil || eCopy.Object == nil {
		return nil, newNilUnderlyingObjectError(e.GetKind())
	}

	diff, err := jsondiff.Compare(e.Object, eCopy.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to compare %s: %w", e.GetKind(), err)
	}

	return diff, nil
}

// Reget regets the workload to ensure the latest state.
func (e *elasticsearch) Reget(clientsets *Clientsets, ctx context.Context) error {
	fresh := &unstructured.Unstructured{}
	setGroupVersionKindIfEmpty(fresh, elasticsearchGVK)

	err := clientsets.Client.Get(ctx, ctrlclient.ObjectKey{Namespace: e.GetNamespace(), Name: e.GetName()}, fresh)
	if err != nil {
		return fmt.Errorf("failed to get %s %s/%s: %w", e.GetKind(), e.GetNamespace(), e.GetName(), err)
	}

	e.Unstructured = fresh

	return nil
}

// Update updates the resource with all changes made to it.
func (e *elasticsearch) Update(clientsets *Clientsets, ctx context.Context) error {
	err := clientsets.Client.Update(ctx, e.Unstructured)
	if err != nil {
		return fmt.Errorf("failed to update %s %s/%s: %w", e.GetKind(), e.GetNamespace(), e.GetName(), err)
	}

	return nil
}
