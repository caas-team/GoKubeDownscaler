package scalable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	jsonpatch "github.com/evanphx/json-patch/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	goKubeDownscalerFieldManager  = "gokubedownscaler"
	jsonPatchOperationKey         = "op"
	jsonPatchPathKey              = "path"
	jsonPatchValueKey             = "value"
	annotationNeedFieldManagement = "downscaler/need-field-management"
	annotationOriginalReplicas    = "downscaler/original-replicas"
	deploymentGroupVersion        = "apps/v1"
	deploymentKind                = "Deployment"
	autoscalingRunnerSetKind      = "AutoscalingRunnerSet"
	advancedCronJobKind           = "AdvancedCronJob"
	advancedDaemonSetKind         = "AdvancedDaemonSet"
	broadcastJobKind              = "BroadcastJob"
	cloneSetKind                  = "CloneSet"
	cnpgGroup                     = "postgresql.cnpg.io"
	cnpgVersion                   = "v1"
	cnpgClusterKind               = "Cluster"
	cronJobKind                   = "CronJob"
	daemonSetKind                 = "DaemonSet"
	gatewayKind                   = "Gateway"
	horizontalPodAutoscalerKind   = "HorizontalPodAutoscaler"
	ingressKind                   = "Ingress"
	jobKind                       = "Job"
	helmReleaseKind               = "HelmRelease"
	kafkaStrimziGroup             = "kafka.strimzi.io"
	kafkaStrimziVersion           = "v1"
	kafkaBridgeKind               = "KafkaBridge"
	kafkaConnectKind              = "KafkaConnect"
	kafkaMirrorMaker2Kind         = "KafkaMirrorMaker2"
	kustomizationKind             = "Kustomization"
	mariaDBGroup                  = "k8s.mariadb.com"
	mariaDBVersion                = "v1alpha1"
	mariaDBKind                   = "MariaDB"
	mongoDBCommunityGroup         = "mongodbcommunity.mongodb.com"
	mongoDBCommunityVersion       = "v1"
	mongoDBCommunityKind          = "MongoDBCommunity"
	podDisruptionBudgetKind       = "PodDisruptionBudget"
	postgresqlKind                = "postgresql" // lowercase for postgresqlKind is intentional
	prometheusKind                = "Prometheus"
	rolloutKind                   = "Rollout"
	scaledObjectKind              = "ScaledObject"
	serviceKind                   = "Service"
	stackKind                     = "Stack"
	statefulSetKind               = "StatefulSet"
	applicationKind               = "Application"
)

var errManagedFieldsResourceVersionRequired = errors.New("cannot reset managed fields without a resource version")

// FilterScopeCandidates returns the workloads whose namespace scope is needed by FilterExcluded.
// Workloads not matching includeLabels or whose namespace is excluded by name are dropped,
// so their namespaces are never fetched. Namespace label selectors are not applied here,
// as they require the namespace scope itself.
func FilterScopeCandidates(
	workloads []Workload,
	includeLabels util.RegexList,
	excludedNamespaces util.ExcludeNamespaceFilter,
) []Workload {
	candidates := make([]Workload, 0, len(workloads))

	for _, workload := range workloads {
		if !isMatchingLabels(workload, includeLabels) {
			continue
		}

		if excludedNamespaces.Namespaces.CheckMatchesAny(workload.GetNamespace()) {
			continue
		}

		candidates = append(candidates, workload)
	}

	return candidates
}

// clearManagedFieldsPatch creates a merge patch that retains every manager except this controller.
func clearManagedFieldsPatch(managedFields []metav1.ManagedFieldsEntry) ([]byte, error) {
	remainingManagedFields := excludeFieldsManagedByManager(managedFields, goKubeDownscalerFieldManager)

	patch := struct {
		Metadata struct {
			ManagedFields []metav1.ManagedFieldsEntry `json:"managedFields"`
		} `json:"metadata"`
	}{}
	patch.Metadata.ManagedFields = remainingManagedFields

	marshal, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal clear managed fields patch: %w", err)
	}

	return marshal, nil
}

func excludeFieldsManagedByManager(managedFields []metav1.ManagedFieldsEntry, excludedManager string) []metav1.ManagedFieldsEntry {
	remainingManagedFields := make([]metav1.ManagedFieldsEntry, 0, len(managedFields))
	for _, managedField := range managedFields {
		if managedField.Manager != excludedManager {
			remainingManagedFields = append(remainingManagedFields, managedField)
		}
	}

	return remainingManagedFields
}

func patchOptions(manageFields bool) metav1.PatchOptions {
	options := metav1.PatchOptions{}
	if manageFields {
		options.FieldManager = goKubeDownscalerFieldManager
		force := true
		options.Force = &force
	}

	return options
}

func patchControllerRuntimeObject(
	client ctrlclient.Client,
	object ctrlclient.Object,
	patchType types.PatchType,
	patchData []byte,
	manageFields bool,
	ctx context.Context,
) error {
	options := []ctrlclient.PatchOption{}
	if manageFields {
		options = append(options, ctrlclient.FieldOwner(goKubeDownscalerFieldManager), ctrlclient.ForceOwnership)
	}

	if err := client.Patch(ctx, object, ctrlclient.RawPatch(patchType, patchData), options...); err != nil {
		return fmt.Errorf("failed to patch object: %w", err)
	}

	return nil
}

// FilterExcluded filters the workloads to match the includeLabels, excludedNamespaces and excludedWorkloads.
func FilterExcluded(
	workloads []Workload,
	includeLabels util.RegexList,
	excludedNamespaces util.ExcludeNamespaceFilter,
	excludedWorkloads util.ExcludeWorkloadFilter,
	currentNamespaceToMetrics map[string]*metrics.NamespaceMetricsHolder,
	namespaceScopes map[string]*values.NamespaceScope,
	logger *slog.Logger,
) []Workload {
	externallyScaled := getExternallyScaled(workloads)

	if logger == nil {
		logger = slog.Default()
	}

	results := make([]Workload, 0, len(workloads))
	filterDecisionScope := values.ScopeCli.String() + " or " + values.ScopeEnvironment.String()

	for _, workload := range workloads {
		workloadLogger := logger.With(
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
		)

		if currentNamespaceToMetrics != nil {
			_, ok := currentNamespaceToMetrics[workload.GetNamespace()]
			if !ok {
				namespaceMetrics := metrics.NewNamespaceMetricsHolder()
				currentNamespaceToMetrics[workload.GetNamespace()] = namespaceMetrics
			}
		}

		if !isMatchingLabels(workload, includeLabels) {
			workloadLogger.With("decisionScope", filterDecisionScope).Debug(
				"workload is not matching any of the specified labels, excluding it from being scanned",
			)
			currentNamespaceToMetrics[workload.GetNamespace()].IncrementExcludedWorkloadsCount()

			continue
		}

		if isNamespaceExcluded(workload, namespaceScopes, excludedNamespaces) {
			workloadLogger.With("decisionScope", filterDecisionScope).Debug(
				"the workloads namespace is excluded, excluding it from being scanned",
			)
			currentNamespaceToMetrics[workload.GetNamespace()].IncrementExcludedWorkloadsCount()

			continue
		}

		if isWorkloadExcluded(workload, excludedWorkloads) {
			workloadLogger.With("decisionScope", filterDecisionScope).Debug(
				"the workloads name is excluded, excluding it from being scanned",
			)
			currentNamespaceToMetrics[workload.GetNamespace()].IncrementExcludedWorkloadsCount()

			continue
		}

		if isExternallyScaled(workload, externallyScaled) {
			workloadLogger.With("decisionScope", values.ScopeNone.String()).Debug(
				"the workload is scaled externally, excluding it from being scanned",
			)
			currentNamespaceToMetrics[workload.GetNamespace()].IncrementExcludedWorkloadsCount()

			continue
		}

		results = append(results, workload)
	}

	return slices.Clip(results)
}

func IsWorkloadExternallyManaged(workload Workload, workloadsManagers []Workload) bool {
	externallyScaled := getExternallyScaled(workloadsManagers)
	return isExternallyScaled(workload, externallyScaled)
}

type workloadIdentifier struct {
	gvk       schema.GroupVersionKind
	name      string
	namespace string
}

// setGroupVersionKindIfEmpty preserves an existing GVK and only fills it when list/get decoding left TypeMeta empty.
func setGroupVersionKindIfEmpty(obj runtime.Object, gvk schema.GroupVersionKind) {
	if obj == nil {
		return
	}

	if !obj.GetObjectKind().GroupVersionKind().Empty() {
		return
	}

	obj.GetObjectKind().SetGroupVersionKind(gvk)
}

// getExternallyScaled returns identifiers for workloads which are being scaled externally and should therefore be excluded.
func getExternallyScaled(workloads []Workload) []workloadIdentifier {
	externallyScaled := make([]workloadIdentifier, 0, len(workloads))

	for _, workload := range workloads {
		scaledobject := getWorkloadAsScaledObject(workload)
		if scaledobject == nil {
			continue
		}

		var version, group string
		apiVersion := scaledobject.Spec.ScaleTargetRef.APIVersion
		kind := scaledobject.Spec.ScaleTargetRef.Kind

		if apiVersion == "" {
			apiVersion = deploymentGroupVersion
		}

		if kind == "" {
			kind = deploymentKind
		}

		apiVersionSlice := strings.SplitN(apiVersion, "/", 2)
		if len(apiVersionSlice) < 2 {
			group = ""
			version = apiVersionSlice[0]
		} else {
			group = apiVersionSlice[0]
			version = apiVersionSlice[1]
		}

		externallyScaled = append(externallyScaled, workloadIdentifier{
			gvk: schema.GroupVersionKind{
				Kind:    kind,
				Group:   group,
				Version: version,
			},
			name:      scaledobject.Spec.ScaleTargetRef.Name,
			namespace: scaledobject.Namespace,
		})
	}

	return slices.Clip(externallyScaled)
}

// isExternallyScaled checks if the workload matches any of the given workload identifiers.
func isExternallyScaled(workload Workload, externallyScaled []workloadIdentifier) bool {
	workloadGVK := workload.GroupVersionKind()
	workloadName := workload.GetName()
	workloadNamespace := workload.GetNamespace()

	for i := range externallyScaled {
		if !matchesWorkloadIdentifier(&externallyScaled[i], workloadName, workloadNamespace, workloadGVK) {
			continue
		}

		return true
	}

	return false
}

// matchesWorkloadIdentifier checks if the workload matches the given workload identifier.
// Resources are uniquely identified by group, kind, name, and namespace in Kubernetes.
// Version is not checked because multiple API versions can refer to the same resource,
// so version doesn't affect resource identity.
func matchesWorkloadIdentifier(
	wid *workloadIdentifier,
	workloadName, workloadNamespace string,
	workloadGVK schema.GroupVersionKind,
) bool {
	if wid.name != workloadName || wid.namespace != workloadNamespace {
		return false
	}

	if !matchesGVKField(wid.gvk.Group, workloadGVK.Group, false) {
		return false
	}

	if !matchesGVKField(wid.gvk.Kind, workloadGVK.Kind, true) {
		return false
	}

	return true
}

func matchesGVKField(expected, actual string, caseInsensitive bool) bool {
	if expected == "" || actual == "" {
		return true
	}

	if caseInsensitive {
		return strings.EqualFold(expected, actual)
	}

	return expected == actual
}

// getWorkloadAsScaledObject tries to get the given workload as a scaled object.
func getWorkloadAsScaledObject(workload Workload) *scaledObject {
	replicaScaled, isReplicaScaled := workload.(*replicaScaledWorkload)
	if !isReplicaScaled {
		return nil
	}

	scaledObject, isScaledObject := replicaScaled.replicaScaledResource.(*scaledObject)
	if !isScaledObject {
		return nil
	}

	return scaledObject
}

// isMatchingLabels check if the workload is matching any of the specified labels.
func isMatchingLabels(workload Workload, includeLabels util.RegexList) bool {
	if includeLabels == nil {
		return true
	}

	for label, value := range workload.GetLabels() {
		if !includeLabels.CheckMatchesAny(fmt.Sprintf("%s=%s", label, value)) {
			continue
		}

		return true
	}

	return false
}

// isNamespaceExcluded checks if the workloads namespace is excluded.
func isNamespaceExcluded(
	workload Workload,
	namespaceScopes map[string]*values.NamespaceScope,
	excludedNamespaces util.ExcludeNamespaceFilter,
) bool {
	var namespaceLabels map[string]string
	if namespaceScope := namespaceScopes[workload.GetNamespace()]; namespaceScope != nil {
		namespaceLabels = namespaceScope.Labels
	}

	return excludedNamespaces.IsExcluded(workload.GetNamespace(), namespaceLabels)
}

// isWorkloadExcluded checks if the workloads name or labels are excluded.
func isWorkloadExcluded(
	workload Workload,
	excludedWorkloads util.ExcludeWorkloadFilter,
) bool {
	if isManagedByOwnerReference(workload) {
		return true
	}

	return excludedWorkloads.IsExcluded(workload.GetName(), workload.GetLabels())
}

// isSupportedOwnerKind checks whether the owner kind is supported.
func isSupportedOwnerKind(kind string) bool {
	supportedOwnerKinds := map[string]struct{}{
		advancedCronJobKind:         {},
		advancedDaemonSetKind:       {},
		autoscalingRunnerSetKind:    {},
		broadcastJobKind:            {},
		cloneSetKind:                {},
		cnpgClusterKind:             {},
		cronJobKind:                 {},
		daemonSetKind:               {},
		deploymentKind:              {},
		gatewayKind:                 {},
		horizontalPodAutoscalerKind: {},
		ingressKind:                 {},
		jobKind:                     {},
		kafkaBridgeKind:             {},
		kafkaConnectKind:            {},
		kafkaMirrorMaker2Kind:       {},
		kustomizationKind:           {},
		mariaDBKind:                 {},
		mongoDBCommunityKind:        {},
		podDisruptionBudgetKind:     {},
		postgresqlKind:              {},
		prometheusKind:              {},
		rolloutKind:                 {},
		scaledObjectKind:            {},
		serviceKind:                 {},
		stackKind:                   {},
		statefulSetKind:             {},
		helmReleaseKind:             {},
		applicationKind:             {},
	}

	_, supported := supportedOwnerKinds[kind]

	return supported
}

// isManagedByOwnerReference checks if the workload is managed by an owner reference that is in the includedResources list.
func isManagedByOwnerReference(workload Workload) bool {
	for _, ownerReference := range workload.GetOwnerReferences() {
		if ownerReference.Controller == nil || !*ownerReference.Controller {
			continue
		}

		if !isSupportedOwnerKind(ownerReference.Kind) {
			continue
		}

		return true
	}

	return false
}

// setOriginalReplicas sets the original replicas annotation on the workload.
func setOriginalReplicas(replicaCount values.Replicas, workload Workload) {
	annotations := workload.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}

	annotations[annotationOriginalReplicas] = replicaCount.String()

	workload.SetAnnotations(annotations)
}

// getOriginalReplicas gets the original replicas annotation on the workload. nil is undefined.
func getOriginalReplicas(workload Workload) (values.Replicas, error) {
	annotations := workload.GetAnnotations()

	originalReplicasString, ok := annotations[annotationOriginalReplicas]
	if !ok {
		return nil, newOriginalReplicasUnsetError("error: original replicas annotation not set on workload")
	}

	var replica values.Replicas
	replicasValue := values.ReplicasValue{Replicas: &replica}

	if err := replicasValue.Set(originalReplicasString); err != nil {
		return nil, fmt.Errorf("failed to parse original replicas annotation on workload: %w", err)
	}

	return replica, nil
}

// removeOriginalReplicas removes the annotationOriginalReplicas and the pending server-side patch
// annotation from the workload.
func removeOriginalReplicas(workload Workload) {
	annotations := workload.GetAnnotations()
	delete(annotations, annotationOriginalReplicas)
	delete(annotations, annotationNeedFieldManagement)
	workload.SetAnnotations(annotations)
}

// GetPendingServerSidePatch returns the server-side apply patch stored by the admission controller
// in the need-field-management annotation, and whether it still has to be applied.
func GetPendingServerSidePatch(workload Workload) ([]byte, bool) {
	value, ok := workload.GetAnnotations()[annotationNeedFieldManagement]
	if !ok {
		return nil, false
	}

	return []byte(value), true
}

// PendingServerSidePatchRemoval removes the annotation only if it still contains the applied patch.
func PendingServerSidePatchRemoval(patch []byte) ([]byte, error) {
	path := "/metadata/annotations/" + strings.ReplaceAll(annotationNeedFieldManagement, "/", "~1")
	operations := []map[string]string{
		{jsonPatchOperationKey: "test", jsonPatchPathKey: path, jsonPatchValueKey: string(patch)},
		{jsonPatchOperationKey: "remove", jsonPatchPathKey: path},
	}

	data, err := json.Marshal(operations)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal pending patch removal: %w", err)
	}

	return data, nil
}

// derefInt32 safely dereference int32, if not present a default value is set instead.
func derefInt32(p *int32, def int32) int32 {
	if p != nil {
		return *p
	}

	return def
}

// unstructuredReplicasToInt32 converts an unstructured replicas value to int32.
// The Kubernetes JSON decoder returns numbers as float64; int64 is also accepted for robustness.
// Returns false if the type is neither float64 nor int64.
func unstructuredReplicasToInt32(val any) (int32, bool) {
	switch value := val.(type) {
	case int64:
		if value < math.MinInt32 || value > math.MaxInt32 {
			return 0, false
		}

		return int32(value), true

	case float64:
		if value != math.Trunc(value) {
			return 0, false
		}

		if value < math.MinInt32 || value > math.MaxInt32 {
			return 0, false
		}

		return int32(value), true

	default:
		return 0, false
	}
}

// broadcastJobParallelism returns the maximum number of concurrently running pods.
// An omitted value means unlimited, and percentages are relative to the desired pod count.
func broadcastJobParallelism(parallelism *intstr.IntOrString, desired int32) int32 {
	if desired <= 0 {
		return 0
	}

	unlimited := intstr.FromInt32(math.MaxInt32)

	value, err := intstr.GetScaledValueFromIntOrPercent(intstr.ValueOrDefault(parallelism, unlimited), int(desired), true)
	if err != nil || value < 0 {
		return desired
	}

	if value > math.MaxInt32 {
		return desired
	}

	return min(int32(value), desired)
}

// imagePullJobParallelism returns the configured parallelism using the same default as the Kruise controller.
func imagePullJobParallelism(parallelism *intstr.IntOrString) int32 {
	if parallelism == nil {
		return 1
	}

	var value int64

	switch parallelism.Type {
	case intstr.Int:
		value = int64(parallelism.IntVal)
	case intstr.String:
		parsed, err := strconv.ParseInt(parallelism.StrVal, 10, 32)
		if err != nil {
			return 1
		}

		value = parsed
	default:
		return 1
	}

	if value < 0 {
		return 1
	}

	return int32(value)
}

// scalingSummary contains the result of a scaling operation.
type scalingSummary struct {
	SavedResources *metrics.SavedResources
	PatchData      PatchData
	IsUpdateNeeded bool
	From           values.Replicas
	To             values.Replicas
	Attribute      string
}

func logWorkloadScalingMessage(
	action, changedAttribute string,
	workload scalableResource,
	summary *scalingSummary,
	dryRun bool,
	logger *slog.Logger,
) {
	message := "successfully " + action + " workload"
	dryRunMessage := "running in dry run mode, would have sent update request to " + action + " workload"

	if dryRun {
		message = dryRunMessage
	}

	logWorkloadMessage(message, changedAttribute, workload, summary, dryRun, logger)
}

func logWorkloadMessage(
	message, changedAttribute string,
	workload scalableResource,
	summary *scalingSummary,
	dryRun bool,
	logger *slog.Logger,
) {
	args := []any{
		"dryRun", dryRun,
	}
	if changedAttribute != "" {
		args = append(args, "changedAttribute", changedAttribute)
	}

	args = append(args,
		"from", summary.From,
		"to", summary.To,
	)

	if logger == nil {
		logger = slog.Default().With(
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
		)
	}

	logger.Info(message, args...)
}

// PatchData contains both a JSON patch and a Kubernetes server-side apply patch for a workload update.
type PatchData struct {
	JSONPatch     []byte                      `json:"jsonPatch"`
	ApplyPatch    []byte                      `json:"applyPatch"`
	ManagedFields []metav1.ManagedFieldsEntry `json:"managedFields,omitempty"`
}

// createPatchData serializes a JSON Patch that transforms original into modified,
// and also creates an apply patch for server-side apply.
func createPatchData(original, modified Workload) (PatchData, error) {
	result := PatchData{}

	if managedFieldsObject, ok := original.(interface {
		GetManagedFields() []metav1.ManagedFieldsEntry
	}); ok {
		result.ManagedFields = managedFieldsObject.GetManagedFields()
	}

	jsonPatch, err := original.GenerateJSONDiff(modified)
	if err != nil {
		return result, fmt.Errorf("failed to compare scaled workload with its original state: %w", err)
	}

	result.JSONPatch, err = json.Marshal(jsonPatch)
	if err != nil {
		return result, fmt.Errorf("failed to marshal workload patch: %w", err)
	}

	diffPatch, err := original.GeneratePatchDiff(modified)
	if err != nil {
		return result, fmt.Errorf("failed to generate workload patch diff: %w", err)
	}

	result.ApplyPatch = diffPatch

	return result, nil
}

// generateServerSideApplyPatch includes the changed fields and the saved original replicas,
// which must remain in subsequent applies by the same field manager.
func generateServerSideApplyPatch(original, modified runtime.Object) ([]byte, error) {
	meta, ok := modified.(metav1.Object)
	if !ok {
		return nil, newMetaV1DecodingError("modified object doesn't implement metav1.Object")
	}

	origJSON, err := json.Marshal(original)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal original object: %w", err)
	}

	modJSON, err := json.Marshal(modified)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal modified object: %w", err)
	}

	diff, err := jsonpatch.CreateMergePatch(origJSON, modJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to create merge patch: %w", err)
	}

	var patch map[string]any
	if err = json.Unmarshal(diff, &patch); err != nil {
		return nil, fmt.Errorf("failed to unmarshal merge patch: %w", err)
	}

	// server-side apply only expresses fields to own; deletions (null) and server-owned fields are dropped.
	patch, _ = stripNulls(patch).(map[string]any)
	if patch == nil {
		patch = map[string]any{}
	}

	delete(patch, "status")

	gvk := modified.GetObjectKind().GroupVersionKind()
	patch["apiVersion"] = gvk.GroupVersion().String()
	patch["kind"] = gvk.Kind

	metadata := mergeMetadata(patch["metadata"], meta.GetName(), meta.GetNamespace())
	if originalReplicas, exists := meta.GetAnnotations()[annotationOriginalReplicas]; exists {
		annotations, ok := metadata["annotations"].(map[string]any)
		if !ok {
			annotations = map[string]any{}
			metadata["annotations"] = annotations
		}

		annotations[annotationOriginalReplicas] = originalReplicas
	}

	patch["metadata"] = metadata

	result, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal server-side apply patch: %w", err)
	}

	return result, nil
}

// stripNulls recursively removes null values (merge patch deletions) from the given JSON value.
func stripNulls(value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}

	for key, child := range object {
		if child == nil {
			delete(object, key)

			continue
		}

		object[key] = stripNulls(child)
	}

	return object
}

// mergeMetadata keeps only the changed annotations and labels and adds the name and namespace
// that server-side apply requires to identify the object.
func mergeMetadata(diffMetadata any, name, namespace string) map[string]any {
	metadata := map[string]any{"name": name, "namespace": namespace}

	if diff, ok := diffMetadata.(map[string]any); ok {
		for _, key := range []string{"annotations", "labels"} {
			if value, exists := diff[key]; exists {
				metadata[key] = value
			}
		}
	}

	return metadata
}

// PrependManagedFieldsResetJSONPatch removes this controller's managed fields without overwriting concurrent changes.
func PrependManagedFieldsResetJSONPatch(patch []byte, managedFields []metav1.ManagedFieldsEntry, resourceVersion string) ([]byte, error) {
	if resourceVersion == "" {
		return nil, errManagedFieldsResourceVersionRequired
	}

	resetOp := map[string]any{
		jsonPatchOperationKey: "add",
		jsonPatchPathKey:      "/metadata/managedFields",
		jsonPatchValueKey:     excludeFieldsManagedByManager(managedFields, goKubeDownscalerFieldManager),
	}
	versionOp := map[string]any{
		jsonPatchOperationKey: "test", jsonPatchPathKey: "/metadata/resourceVersion", jsonPatchValueKey: resourceVersion,
	}

	if len(patch) == 0 {
		resetPatch, err := json.Marshal([]map[string]any{versionOp, resetOp})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal managed fields reset patch: %w", err)
		}

		return resetPatch, nil
	}

	var patchOps []map[string]any
	if err := json.Unmarshal(patch, &patchOps); err != nil {
		return nil, fmt.Errorf("failed to decode JSON patch: %w", err)
	}

	patchOps = append([]map[string]any{versionOp, resetOp}, patchOps...)

	patchedOps, err := json.Marshal(patchOps)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal managed fields reset patch: %w", err)
	}

	return patchedOps, nil
}

// AddNeedFieldManagementAnnotationToPatch adds the need-field-management annotation to the JSON patch returned by the admission webhook.
// The annotation value is the server-side apply patch itself, to be applied later by the downscaler.
func AddNeedFieldManagementAnnotationToPatch(patch, serverSidePatch []byte) ([]byte, error) {
	if len(patch) == 0 {
		return patch, nil
	}

	patchOps := make([]map[string]any, 0, 1)
	if err := json.Unmarshal(patch, &patchOps); err != nil {
		return nil, fmt.Errorf("failed to decode admission JSON patch: %w", err)
	}

	for _, op := range patchOps {
		if op["path"] == "/metadata/annotations/"+strings.ReplaceAll(annotationNeedFieldManagement, "/", "~1") {
			return patch, nil
		}
	}

	patchOps = append(patchOps, map[string]any{
		jsonPatchOperationKey: "add",
		jsonPatchPathKey:      "/metadata/annotations/" + strings.ReplaceAll(annotationNeedFieldManagement, "/", "~1"),
		jsonPatchValueKey:     string(serverSidePatch),
	})

	updatedPatch, err := json.Marshal(patchOps)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal field-management annotation patch: %w", err)
	}

	return updatedPatch, nil
}
