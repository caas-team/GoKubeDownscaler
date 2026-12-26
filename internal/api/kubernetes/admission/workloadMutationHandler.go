package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/caas-team/gokubedownscaler/internal/api/kubernetes"
	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/policy"
	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	admissionv1 "k8s.io/api/admission/v1"
)

// WorkloadMutationHandler is a struct that implements the admissionHandler interface.
type WorkloadMutationHandler struct {
	client               kubernetes.Client
	scopeCli             *values.Scope
	scopeEnv             *values.Scope
	scopeDefault         *values.Scope
	serverSidePatching   bool
	includeNamespaces    *[]string
	dryRun               bool
	includeLabels        *util.RegexList
	excludeNamespaces    *util.ExcludeNamespaceFilter
	excludeWorkloads     *util.ExcludeWorkloadFilter
	includeResourcesSet  map[string]struct{}
	metricsEnabled       bool
	admissionMetrics     *metrics.AdmissionMetrics
	downscalePolicy      bool
	disableWorkloadScope *util.WorkloadScopeFilter
}

func workloadLogger(workload scalable.Workload) *slog.Logger {
	return slog.Default().With(
		"workload", workload.GetName(),
		"namespace", workload.GetNamespace(),
		"kind", workload.GroupVersionKind().Kind,
	)
}

// NewWorkloadMutationHandler creates a new WorkloadMutationHandler.
func NewWorkloadMutationHandler(
	client kubernetes.Client,
	scopeCli, scopeEnv, scopeDefault *values.Scope,
	dryRun bool,
	includeNamespaces *[]string,
	includeLabels *util.RegexList,
	excludeNamespaces *util.ExcludeNamespaceFilter,
	excludeWorkloads *util.ExcludeWorkloadFilter,
	includeResources map[string]struct{},
	metricsEnabled bool,
	serverSidePatching bool,
	admissionMetrics *metrics.AdmissionMetrics,
	downscalePolicy bool,
	disableWorkloadScope *util.WorkloadScopeFilter,
) *WorkloadMutationHandler {
	return &WorkloadMutationHandler{
		client:               client,
		scopeCli:             scopeCli,
		scopeEnv:             scopeEnv,
		scopeDefault:         scopeDefault,
		dryRun:               dryRun,
		includeNamespaces:    includeNamespaces,
		includeLabels:        includeLabels,
		excludeNamespaces:    excludeNamespaces,
		excludeWorkloads:     excludeWorkloads,
		includeResourcesSet:  includeResources,
		metricsEnabled:       metricsEnabled,
		serverSidePatching:   serverSidePatching,
		admissionMetrics:     admissionMetrics,
		downscalePolicy:      downscalePolicy,
		disableWorkloadScope: disableWorkloadScope,
	}
}

// failureReview builds the review returned when the mutation cannot be evaluated because of an error.
func (v *WorkloadMutationHandler) failureReview(
	review *admissionv1.AdmissionReview,
	workload scalable.Workload,
	metricsEnabled bool,
	failureMessage string,
	err error,
	logger *slog.Logger,
) *admissionv1.AdmissionReview {
	logger.Debug(failureMessage, "error", err, "dryRun", v.dryRun)

	v.admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, true, workload.GetNamespace())

	return newReviewResponse(review.Request.UID, true, http.StatusAccepted, failureMessage, true, v.dryRun)
}

// skipReview builds the review returned when the workload is excluded from mutation.
func (v *WorkloadMutationHandler) skipReview(
	review *admissionv1.AdmissionReview,
	workload scalable.Workload,
	metricsEnabled bool,
	message string,
) *admissionv1.AdmissionReview {
	v.admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

	return newReviewResponse(review.Request.UID, true, http.StatusAccepted, message, false, v.dryRun)
}

// namespaceScopeOf returns the cached namespace scope, fetching and caching it when missing.
func (v *WorkloadMutationHandler) namespaceScopeOf(
	ctx context.Context,
	namespace string,
	namespaceScopes map[string]*values.NamespaceScope,
) (*values.NamespaceScope, error) {
	if namespaceScope := namespaceScopes[namespace]; namespaceScope != nil {
		return namespaceScope, nil
	}

	namespaceScope, err := v.client.GetNamespaceScope(namespace, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get namespace scope: %w", err)
	}

	namespaceScopes[namespace] = namespaceScope

	return namespaceScope, nil
}

// prefetchNamespaceScopes fetches the namespace scope only when the namespace label selector needs it.
func (v *WorkloadMutationHandler) prefetchNamespaceScopes(
	ctx context.Context,
	workload scalable.Workload,
) (map[string]*values.NamespaceScope, error) {
	namespaceScopes := map[string]*values.NamespaceScope{}

	if v.excludeNamespaces.NamespaceSelector.String() == "" {
		return namespaceScopes, nil
	}

	if _, err := v.namespaceScopeOf(ctx, workload.GetNamespace(), namespaceScopes); err != nil {
		return nil, err
	}

	return namespaceScopes, nil
}

// getWorkloadScope parses the workload scope from the workload annotations.
// An empty scope is returned if the workload scope is disabled for the workload's namespace.
func (v *WorkloadMutationHandler) getWorkloadScope(
	workload scalable.Workload,
	namespaceLabels map[string]string,
	eventLogger util.ResourceLogger,
	ctx context.Context,
	logger *slog.Logger,
) (*values.Scope, error) {
	scopeWorkload := values.NewScope()

	if v.disableWorkloadScope.IsDisabled(workload.GetNamespace(), namespaceLabels) {
		logger.Debug(
			"workload scope is disabled for the namespace, ignoring workload annotations",
			"workload annotations", workload.GetAnnotations(),
		)

		return scopeWorkload, nil
	}

	logger.Debug("parsing workload scope from annotations", "workload annotations", workload.GetAnnotations())

	if err := scopeWorkload.GetScopeFromAnnotations(workload.GetAnnotations(), eventLogger, logger, ctx); err != nil {
		return nil, fmt.Errorf("failed to parse workload scope from annotations: %w", err)
	}

	return scopeWorkload, nil
}

// getDownscalePolicyScope gets the scope of the DownscalePolicy applying to the workload.
// An empty scope is returned if the feature is disabled or no policy applies.
func (v *WorkloadMutationHandler) getDownscalePolicyScope(
	workload scalable.Workload,
	ctx context.Context,
	logger *slog.Logger,
) (*values.Scope, error) {
	if !v.downscalePolicy {
		return values.NewScope(), nil
	}

	policies, err := v.client.GetDownscalePolicies([]string{workload.GetNamespace()}, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get downscale policies: %w", err)
	}

	winner, _ := policy.FindApplicable(policies, workload)
	if winner == nil {
		return values.NewScope(), nil
	}

	logger.Debug("applying downscale policy", "downscalePolicy", winner.Object.Name)

	return winner.Scope, nil
}

// HandleWorkloadMutation handles the validation of a workload.
func (v *WorkloadMutationHandler) HandleWorkloadMutation(ctx context.Context, writer http.ResponseWriter, request *http.Request) {
	input, err := parseAdmissionReviewFromRequest(request)
	if err != nil {
		slog.Error("error encountered while parsing the request", "error", err)
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	workload, err := scalable.ParseWorkloadFromRawObject(strings.ToLower(input.Request.Kind.Kind), input.Request.Object.Raw)
	if err != nil {
		slog.Error("error encountered while parsing the workload", "error", err)

		response := newReviewResponse(
			input.Request.UID,
			true,
			http.StatusAccepted,
			"failed to parse workload from raw object",
			true,
			v.dryRun,
		)
		sendAdmissionReviewResponse(writer, response)

		return
	}

	logger := workloadLogger(workload)
	logger.Info("received validation request for workload")

	out, err := v.evaluateWorkloadMutation(ctx, workload, input, v.metricsEnabled, logger)
	if err != nil {
		var scalingRefusedErr *scalable.ScalingRefusedError
		if errors.As(err, &scalingRefusedErr) {
			logger.Warn("scaling refused", "error", err)
		} else {
			slog.Error("error encountered while validating workload", "error", err)
		}

		sendAdmissionReviewResponse(writer, out)

		return
	}

	sendAdmissionReviewResponse(writer, out)
}

// evaluateWorkloadMutation validates the workload and returns an AdmissionReview.
func (v *WorkloadMutationHandler) evaluateWorkloadMutation(
	ctx context.Context,
	workload scalable.Workload,
	review *admissionv1.AdmissionReview,
	metricsEnabled bool,
	logger *slog.Logger,
) (*admissionv1.AdmissionReview, error) {
	logger.Info("evaluating mutation on workload")

	// check if namespace is included
	slog.Debug("checking included namespaces")

	if v.includeNamespaces != nil && len(*v.includeNamespaces) > 0 && !slices.Contains(*v.includeNamespaces, workload.GetNamespace()) {
		logger.Info(
			"workload namespace is not in the list of included namespaces, excluding it from downscaling",
			"dryRun", v.dryRun,
		)

		return v.skipReview(
			review,
			workload,
			metricsEnabled,
			"workload namespace is not in the list of included namespaces, excluding it from downscaling",
		), nil
	}

	// check if workload is externally managed
	slog.Debug("checking external scaling conditions")

	externalScalingReview, err := v.evaluateWorkloadExternalScalingCondition(ctx, workload, *review, logger)
	if !errors.Is(err, ErrNoExternalScaling) {
		logger.Info("workload is controlled by keda scaledobjects, excluding it")
		v.admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return externalScalingReview, err
	}

	slog.Debug("checking labels, excluded namespaces and excluded workloads")

	namespaceScopes, err := v.prefetchNamespaceScopes(ctx, workload)
	if err != nil {
		return v.failureReview(review, workload, metricsEnabled, "failed to get namespace scope from annotations", err, logger), err
	}

	workloads := scalable.FilterExcluded(
		[]scalable.Workload{workload},
		*v.includeLabels,
		*v.excludeNamespaces,
		*v.excludeWorkloads,
		nil,
		namespaceScopes,
		logger,
	)

	if len(workloads) == 0 {
		logger.Info("workload is excluded from downscaling", "dryRun", v.dryRun)

		return v.skipReview(
			review,
			workload,
			metricsEnabled,
			"workload is excluded from downscaling, doesn't need mutation",
		), nil
	}

	slog.Debug("scanning over workloads matching filters", "amount", len(workloads))

	return v.evaluateWorkloadScopes(ctx, workloads[0], review, namespaceScopes, metricsEnabled, logger)
}

// evaluateWorkloadScopes resolves the scopes of the workload and decides whether it should be scaled.
func (v *WorkloadMutationHandler) evaluateWorkloadScopes(
	ctx context.Context,
	workload scalable.Workload,
	review *admissionv1.AdmissionReview,
	namespaceScopes map[string]*values.NamespaceScope,
	metricsEnabled bool,
	logger *slog.Logger,
) (*admissionv1.AdmissionReview, error) {
	eventLogger := kubernetes.NewEventLoggerForWorkload(v.client, workload)

	namespaceScope, err := v.namespaceScopeOf(ctx, workload.GetNamespace(), namespaceScopes)
	if err != nil {
		return v.failureReview(review, workload, metricsEnabled, "failed to get namespace scope from annotations", err, logger), err
	}

	scopePolicy, err := v.getDownscalePolicyScope(workload, ctx, logger)
	if err != nil {
		return v.failureReview(review, workload, metricsEnabled, "failed to get downscale policy scope", err, logger), err
	}

	scopeWorkload, err := v.getWorkloadScope(workload, namespaceScope.Labels, eventLogger, ctx, logger)
	if err != nil {
		return v.failureReview(review, workload, metricsEnabled, "failed to parse workload scope from annotations", err, logger), err
	}

	scopes := values.Scopes{scopeWorkload, scopePolicy, namespaceScope.Scope, v.scopeCli, v.scopeEnv, v.scopeDefault}

	logger.Debug("finished parsing all scopes", "scopes", scopes)

	if scopes.GetExcluded(scopes) {
		logger.Info("workload is excluded from mutation", "dryRun", v.dryRun)

		return v.skipReview(
			review,
			workload,
			metricsEnabled,
			"workload is excluded from downscaling, doesn't need mutation",
		), nil
	}

	decision := scopes.GetCurrentScaling()

	return evaluateWorkloadScalingConditions(
		decision.Scaling,
		workload,
		scopes,
		review,
		v.dryRun,
		metricsEnabled,
		v.serverSidePatching,
		v.admissionMetrics,
	)
}

// evaluateWorkloadScalingConditions scales the given workload according to the given wanted scaling state.
func evaluateWorkloadScalingConditions(
	scaling values.Scaling,
	workload scalable.Workload,
	scopes values.Scopes,
	review *admissionv1.AdmissionReview,
	dryRun bool,
	metricsEnabled bool,
	serverSidePatching bool,
	admissionMetrics *metrics.AdmissionMetrics,
) (*admissionv1.AdmissionReview, error) {
	if scaling == values.ScalingNone {
		slog.Debug(
			"scaling is not set by any scope, skipping",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"dryRun", dryRun,
		)

		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"scaling configuration is not set for workload",
			false,
			dryRun,
		), nil
	}

	if scaling == values.ScalingIgnore {
		slog.Debug(
			"scaling is ignored, skipping",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"dryRun", dryRun,
		)

		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"scaling configuration is ignored for workload",
			false,
			dryRun,
		), nil
	}

	if scaling == values.ScalingIncomplete {
		slog.Debug(
			"scaling configuration incomplete missing values in timespan, skipping",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"dryRun", dryRun,
		)

		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"scaling configuration incomplete missing values in timespan, skipping",
			false,
			dryRun,
		), nil
	}

	if scaling == values.ScalingMultiple {
		err := newScalingInvalidError(
			`scaling values matched to multiple states.
this is the result of a faulty configuration where on a scope there is multiple values with the same priority
setting different scaling states at the same time (e.g. downtime-period and uptime-period or force-downtime and force-uptime)`,
		)

		slog.Debug(
			"scaling configuration is invalid for workload",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"error", err,
			"dryRun", dryRun,
		)

		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return newReviewResponse(review.Request.UID,
			true,
			http.StatusAccepted,
			"scaling configuration is invalid for workload",
			false,
			dryRun), err
	}

	if scaling == values.ScalingDown {
		slog.Info(
			"mutating workload matching scaling down condition",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"dryRun", dryRun,
		)

		downscaleReplicas, err := scopes.GetDownscaleReplicas()
		if err != nil {
			slog.Debug("failed to get downscale replicas from scopes",
				"workload", workload.GetName(),
				"namespace", workload.GetNamespace(),
				"kind", workload.GroupVersionKind().Kind,
				"error", err,
				"dryRun", dryRun)

			admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

			return newReviewResponse(
				review.Request.UID,
				true,
				http.StatusAccepted,
				"failed to get downscaleReplicas",
				true,
				dryRun,
			), err
		}

		response, err := mutateWorkload(workload, review, downscaleReplicas, dryRun, metricsEnabled, serverSidePatching, admissionMetrics)
		if err != nil {
			return response, err
		}

		return response, nil
	}

	if scaling == values.ScalingUp {
		slog.Debug("workload matches scaling up conditions, skipping",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"dryRun", dryRun)

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"workload matches scaling up conditions",
			false,
			dryRun,
		), nil
	}

	slog.Debug("workload doesn't match any scaling condition, skipping",
		"workload", workload.GetName(),
		"namespace", workload.GetNamespace(),
		"kind", workload.GroupVersionKind().Kind,
		"dryRun", dryRun)

	return newReviewResponse(
		review.Request.UID,
		true,
		http.StatusAccepted,
		"workload doesn't match any scaling condition",
		false,
		dryRun,
	), nil
}

// evaluateWorkloadExternalScalingCondition checks if the workload is externally managed.
func (v *WorkloadMutationHandler) evaluateWorkloadExternalScalingCondition(
	ctx context.Context,
	workload scalable.Workload,
	review admissionv1.AdmissionReview,
	logger *slog.Logger,
) (*admissionv1.AdmissionReview, error) {
	if _, ok := v.includeResourcesSet["scaledobjects"]; !ok {
		return nil, ErrNoExternalScaling
	}

	scaledObjects, err := v.client.GetScaledObjects(workload.GetNamespace(), ctx)
	if err != nil {
		logger.Error(
			"failed to get scaledobjects from namespace",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"error", err,
			"dryRun", v.dryRun,
		)

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"failed to get scaledobjects from namespace to evaluate external scaling condition",
			true,
			v.dryRun,
		), err
	}

	if scalable.IsWorkloadExternallyManaged(workload, scaledObjects) {
		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"workload is excluded from downscaling, externally managed",
			false,
			v.dryRun,
		), nil
	}

	return nil, ErrNoExternalScaling
}

// mutateWorkload mutates the workload by scaling it down based on the scopes.
func mutateWorkload(
	workload scalable.Workload,
	review *admissionv1.AdmissionReview,
	downscaleReplicas values.Replicas,
	dryRun bool,
	metricsEnabled bool,
	serverSidePatching bool,
	admissionMetrics *metrics.AdmissionMetrics,
) (*admissionv1.AdmissionReview, error) {
	// generate a deep copy of the workload to be able to generate a comparison patch
	workloadCopy, err := workload.Copy()
	if err != nil {
		slog.Error("failed to deep copy workload",
			"workload", workload.GetName(),
			"namespace", workload.GetNamespace(),
			"kind", workload.GroupVersionKind().Kind,
			"error", err,
			"dryRun", dryRun)

		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"failed to deep copy workload",
			true,
			dryRun,
		), err
	}

	summary, err := workloadCopy.ScaleDown(downscaleReplicas, nil)
	if err != nil {
		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, true, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"failed to scale down workload",
			true,
			dryRun,
		), err
	}

	if !summary.IsUpdateNeeded {
		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())
		return newReviewResponse(review.Request.UID, true, http.StatusAccepted, "workload already scaled down", false, dryRun), nil
	}

	patch, err := workload.GenerateJSONDiff(workloadCopy)
	if err != nil {
		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, true, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"failed to compare workload",
			true,
			dryRun,
		), err
	}

	slog.Debug("comparison patch correctly generated", "patch", patch.String())

	// convert the patch into JSON format
	jsonPatch, err := json.Marshal(patch)
	if err != nil {
		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, true, workload.GetNamespace())

		return newReviewResponse(
			review.Request.UID,
			true,
			http.StatusAccepted,
			"failed to marshal patch",
			true,
			dryRun,
		), err
	}

	if serverSidePatching {
		var workloadServerSidePatch []byte

		workloadServerSidePatch, err = workload.GeneratePatchDiff(workloadCopy)
		if err == nil {
			jsonPatch, err = scalable.AddNeedFieldManagementAnnotationToPatch(jsonPatch, workloadServerSidePatch)
		}

		if err != nil {
			admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, true, workload.GetNamespace())

			return newReviewResponse(
				review.Request.UID,
				true,
				http.StatusAccepted,
				"failed to add field-management annotation to patch",
				true,
				dryRun,
			), err
		}
	}

	if !dryRun {
		admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, true, false, workload.GetNamespace())
		return newPatchReviewResponse(review.Request.UID, jsonPatch)
	}

	admissionMetrics.UpdateValidateWorkloadAdmissionRequestsTotal(metricsEnabled, false, false, workload.GetNamespace())

	return newReviewResponse(
		review.Request.UID,
		true,
		http.StatusAccepted,
		"would have patched workload",
		false,
		dryRun,
	), nil
}
