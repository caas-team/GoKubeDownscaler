package scalable

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	"github.com/wI2L/jsondiff"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// annotationDriftIgnoreAdded lists the targets ("group/kind") for which the downscaler, and not the user,
// added an ignore rule, so that only those rules are removed again.
const annotationDriftIgnoreAdded = "downscaler/drift-ignore-added"

// getHelmReleasesGitops is the getResourceFunc for HelmReleases scaled through driftDetection.ignore.
// HelmReleases left scaled down are still returned while targets are configured, so they get restored.
func getHelmReleasesGitops(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	var releases helmv2.HelmReleaseList

	err := clientsets.Client.List(ctx, &releases, ctrlclient.InNamespace(namespace))
	if err != nil {
		return nil, fmt.Errorf("failed to get helmreleases: %w", err)
	}

	targets := helmReleaseGitopsTargets(gitopsScalingTargets())

	results := make([]Workload, 0, len(releases.Items))
	for i := range releases.Items {
		release := &releases.Items[i]
		setGroupVersionKindIfEmpty(release, helmv2.GroupVersion.WithKind(helmReleaseKind))

		if !isScaledByHelmReleaseGitops(release) && len(targets) == 0 {
			continue
		}

		results = append(results, &suspendScaledWorkload{&helmReleaseGitops{
			helmRelease: &helmRelease{release},
			targets:     targets,
		}})
	}

	return results, nil
}

// helmReleaseGitops is a HelmRelease scaled by adding ignore rules to spec.driftDetection.ignore.
// Only the HelmRelease is changed, the HelmRelease itself is never a target since it is not part of its own manifest.
type helmReleaseGitops struct {
	*helmRelease
	targets []ScalingTarget
}

// logUpscaleSuccessful logs the driftDetection.ignore transition for an upscale.
func (h *helmReleaseGitops) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("unsuspended", "driftDetection.ignore", h, summary, dryRun, logger)
}

// logDownscaleSuccessful logs the driftDetection.ignore transition for a downscale.
func (h *helmReleaseGitops) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("suspended", "driftDetection.ignore", h, summary, dryRun, logger)
}

// getSuspend returns whether the HelmRelease is scaled down and the target downscale state.
//
//nolint:nonamedreturns // required to better understand the function
func (h *helmReleaseGitops) getSuspend() (currentValue, targetDownscaleState values.Replicas) {
	scaledDown := isScaledByHelmReleaseGitops(h.HelmRelease)

	return values.BooleanReplicas(scaledDown), values.BooleanReplicas(true)
}

// setSuspend adds the ignore rules for every target when suspending and removes them when resuming.
func (h *helmReleaseGitops) setSuspend(suspend bool) {
	// when suspending, spec.suspend is left alone and only ignore rules are added so Flux stops reverting the scaled workloads
	if suspend {
		addHelmReleaseIgnoreRules(h.HelmRelease, h.targets)

		return
	}

	// when resuming, remove the ignore rules that were added when the HelmRelease was suspended.
	// For example, if "deployments" was included back then but is not anymore, its rule is still on the
	// HelmRelease. Using only the current targets would miss it, so every known target is used instead.
	removeHelmReleaseIgnoreRules(h.HelmRelease, helmReleaseGitopsTargets(allGitopsTargets()))
}

// Copy creates a deep copy of the HelmRelease that keeps the helmreleases:gitops wrapper.
func (h *helmReleaseGitops) Copy() (Workload, error) {
	if h.HelmRelease == nil {
		return nil, newNilUnderlyingObjectError(h.Kind)
	}

	return &suspendScaledWorkload{&helmReleaseGitops{
		helmRelease: &helmRelease{HelmRelease: h.DeepCopy()},
		targets:     h.targets,
	}}, nil
}

// GenerateJSONDiff compares two helmreleases:gitops workloads.
func (h *helmReleaseGitops) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	unwrapped, err := unwrapHelmReleaseGitopsCopy(workloadCopy)
	if err != nil {
		return nil, err
	}

	return h.helmRelease.GenerateJSONDiff(unwrapped)
}

// GeneratePatchDiff generates the server-side apply patch for two helmreleases:gitops workloads.
func (h *helmReleaseGitops) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	unwrapped, err := unwrapHelmReleaseGitopsCopy(workloadCopy)
	if err != nil {
		return nil, err
	}

	return h.helmRelease.GeneratePatchDiff(unwrapped)
}

// unwrapHelmReleaseGitopsCopy converts a workload wrapping a helmReleaseGitops into one wrapping the plain helmRelease,
// which is the type the shared diff functions expect.
//
//nolint:varnamelen //they don't harm in this context
func unwrapHelmReleaseGitopsCopy(workload Workload) (Workload, error) {
	ssw, ok := workload.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workload)
	}

	gitops, ok := ssw.suspendScaledResource.(*helmReleaseGitops)
	if !ok {
		return nil, newExpectTypeGotTypeError((*helmReleaseGitops)(nil), ssw.suspendScaledResource)
	}

	return &suspendScaledWorkload{gitops.helmRelease}, nil
}

// helmReleaseGitopsTargets returns the targets that apply to the manifest of a HelmRelease.
// The HelmRelease kind itself is removed, since it is never part of its own manifest.
func helmReleaseGitopsTargets(targets []ScalingTarget) []ScalingTarget {
	return slices.DeleteFunc(slices.Clone(targets), func(target ScalingTarget) bool {
		return target.Group == helmv2.GroupVersion.Group && target.Kind == helmReleaseKind
	})
}

// jsonPointersFromPaths converts dotted scaling paths such as spec.replicas into the JSON pointers used by Flux.
func jsonPointersFromPaths(paths []string) []string {
	pointers := make([]string, 0, len(paths))
	for _, path := range paths {
		pointers = append(pointers, "/"+strings.ReplaceAll(path, ".", "/"))
	}

	return pointers
}

// isOwnedIgnoreRule reports whether the rule is the one the downscaler adds for the target.
func isOwnedIgnoreRule(rule helmv2.IgnoreRule, target ScalingTarget) bool {
	return rule.Target != nil &&
		rule.Target.Group == target.Group &&
		rule.Target.Kind == target.Kind &&
		slices.Equal(rule.Paths, jsonPointersFromPaths(target.ScalingPaths))
}

// hasOwnedIgnoreRule reports whether any ignore rule for one of the targets is present on the HelmRelease.
func hasOwnedIgnoreRule(release *helmv2.HelmRelease, targets []ScalingTarget) bool {
	if release.Spec.DriftDetection == nil {
		return false
	}

	return slices.ContainsFunc(release.Spec.DriftDetection.Ignore, func(rule helmv2.IgnoreRule) bool {
		return slices.ContainsFunc(targets, func(target ScalingTarget) bool {
			return isOwnedIgnoreRule(rule, target)
		})
	})
}

// isScaledByHelmReleaseGitops reports whether the HelmRelease was scaled down through driftDetection.ignore.
// The rules alone are not enough, since users can add them themselves; the original-replicas annotation proves ownership.
// Any target recorded as added, or any owned rule for a current target, keeps the HelmRelease counted as scaled.
func isScaledByHelmReleaseGitops(release *helmv2.HelmRelease) bool {
	_, hasOriginalReplicas := release.Annotations[annotationOriginalReplicas]
	if !hasOriginalReplicas {
		return false
	}

	return release.Annotations[annotationDriftIgnoreAdded] != "" ||
		hasOwnedIgnoreRule(release, helmReleaseGitopsTargets(allGitopsTargets()))
}

// ignoreRuleKey identifies the target of an ignore rule in the annotationDriftIgnoreAdded list.
func ignoreRuleKey(target ScalingTarget) string {
	return target.Group + "/" + target.Kind
}

// addHelmReleaseIgnoreRules adds an ignore rule per target, skipping the rules that are already present.
// Only the targets whose rule was added here are recorded in annotationDriftIgnoreAdded.
func addHelmReleaseIgnoreRules(release *helmv2.HelmRelease, targets []ScalingTarget) {
	if release.Spec.DriftDetection == nil {
		release.Spec.DriftDetection = &helmv2.DriftDetection{}
	}

	ignore := release.Spec.DriftDetection.Ignore

	var keys []string
	if value := release.Annotations[annotationDriftIgnoreAdded]; value != "" {
		keys = strings.Split(value, ",")
	}

	for _, target := range targets {
		if slices.ContainsFunc(ignore, func(rule helmv2.IgnoreRule) bool {
			return isOwnedIgnoreRule(rule, target)
		}) {
			continue
		}

		ignore = append(ignore, helmv2.IgnoreRule{
			Paths:  jsonPointersFromPaths(target.ScalingPaths),
			Target: &kustomize.Selector{Group: target.Group, Kind: target.Kind},
		})
		keys = append(keys, ignoreRuleKey(target))
	}

	release.Spec.DriftDetection.Ignore = ignore

	if len(keys) == 0 {
		return
	}

	if release.Annotations == nil {
		release.Annotations = map[string]string{}
	}

	release.Annotations[annotationDriftIgnoreAdded] = strings.Join(keys, ",")
}

// removeHelmReleaseIgnoreRules removes the ignore rules the downscaler added for the targets.
// Rules that were already present before suspending are kept, and an empty driftDetection is dropped again.
func removeHelmReleaseIgnoreRules(release *helmv2.HelmRelease, targets []ScalingTarget) {
	var added []string
	if value := release.Annotations[annotationDriftIgnoreAdded]; value != "" {
		added = strings.Split(value, ",")
	}

	delete(release.Annotations, annotationDriftIgnoreAdded)

	if release.Spec.DriftDetection == nil {
		return
	}

	var remaining []helmv2.IgnoreRule

	for _, rule := range release.Spec.DriftDetection.Ignore {
		downscalerAdded := slices.ContainsFunc(targets, func(target ScalingTarget) bool {
			return isOwnedIgnoreRule(rule, target) && slices.Contains(added, ignoreRuleKey(target))
		})
		if !downscalerAdded {
			remaining = append(remaining, rule)
		}
	}

	release.Spec.DriftDetection.Ignore = remaining

	if release.Spec.DriftDetection.Mode == "" && len(remaining) == 0 {
		release.Spec.DriftDetection = nil
	}
}
