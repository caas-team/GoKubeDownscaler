package scalable

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	argocd "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/wI2L/jsondiff"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// annotationRespectIgnoreDifferencesAdded marks that the downscaler, and not the user, added the
// RespectIgnoreDifferences sync option, so that it is only removed again in that case.
const annotationRespectIgnoreDifferencesAdded = "downscaler/respect-ignore-differences-added"

// annotationGitopsManagerAdded lists the entries ("group/kind") to which the downscaler, and not the user,
// added the manager, so that only those are removed again.
const annotationGitopsManagerAdded = "downscaler/gitops-manager-added"

const syncOptionRespectIgnoreDifferences = "RespectIgnoreDifferences=true"

// getApplicationsGitops is the getResourceFunc for Argo Applications scaled through spec.ignoreDifferences.
// Applications left scaled down by the selfHeal mode are still returned, so they get restored after a mode switch.
func getApplicationsGitops(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	applications, err := clientsets.ArgoCD.ArgoprojV1alpha1().Applications(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get applications: %w", err)
	}

	targets := gitopsScalingTargets()

	results := make([]Workload, 0, len(applications.Items))
	for i := range applications.Items {
		app := &applications.Items[i]
		setGroupVersionKindIfEmpty(app, argocd.SchemeGroupVersion.WithKind(applicationKind))

		if !isScaledByGitops(app) && !isScaledBySelfHeal(app) && len(targets) == 0 {
			continue
		}

		results = append(results, &suspendScaledWorkload{&applicationGitops{application: &application{app}, targets: targets}})
	}

	return results, nil
}

// applicationGitops is an Argo Application scaled by adding gokubedownscaler as a trusted managed fields manager
// in spec.ignoreDifferences. Only the Application is changed.
type applicationGitops struct {
	*application
	targets []ScalingTarget
}

// LogUpscaleSuccessful logs the ignoreDifferences transition for an upscale.
func (a *applicationGitops) logUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("unsuspended", "ignoreDifferences", a, summary, dryRun, logger)
}

// LogDownscaleSuccessful logs the ignoreDifferences transition for a downscale.
func (a *applicationGitops) logDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger) {
	logWorkloadScalingMessage("suspended", "ignoreDifferences", a, summary, dryRun, logger)
}

// getSuspend returns whether the Application is scaled down and the target downscale state.
// An Application left scaled down by the selfHeal mode counts as scaled down.
//
// nolint: nonamedreturns // required to better understand the function
func (a *applicationGitops) getSuspend() (currentValue, targetDownscaleState values.Replicas) {
	scaledDown := isScaledByGitops(a.Application) || isScaledBySelfHeal(a.Application)

	return values.BooleanReplicas(scaledDown), values.BooleanReplicas(true)
}

// setSuspend adds gokubedownscaler as a managed fields manager for every included group/kind when
// suspending. When resuming it removes the manager, or re-enables selfHeal if the selfHeal mode scaled it down.
func (a *applicationGitops) setSuspend(suspend bool) {
	if !suspend {
		// this only happens when switching modes, the Application was left scaled down by the selfHeal mode
		// so selfHeal is simply turned back on
		if isScaledBySelfHeal(a.Application) {
			a.application.setSuspend(false)

			return
		}

		// remove the manager and sync option the downscaler added.
		restoreGitopsSettings(a.Application)

		return
	}

	// make Argo skip ignored fields on sync too, not only when diffing
	if len(a.targets) > 0 {
		addRespectIgnoreDifferences(a.Application)
	}

	// keep track of the entries added by the downscaler (stored in an annotation), so that resuming
	// removes only those and never the ones the user wrote
	added := splitAnnotationList(a.Annotations[annotationGitopsManagerAdded])

	// make sure gokubedownscaler is a managed fields manager for every target group/kind
	for _, target := range a.targets {
		// Reuse a user-defined ignoreDifferences entry for the same group/kind if there is one.
		index := slices.IndexFunc(a.Spec.IgnoreDifferences, func(entry argocd.ResourceIgnoreDifferences) bool {
			return entry.Group == target.Group && entry.Kind == target.Kind
		})

		if index < 0 {
			// there is no entry for this group/kind yet, so one is created that only carries our manager
			a.Spec.IgnoreDifferences = append(a.Spec.IgnoreDifferences, argocd.ResourceIgnoreDifferences{
				Group:                 target.Group,
				Kind:                  target.Kind,
				ManagedFieldsManagers: []string{goKubeDownscalerFieldManager},
			})
			added = append(added, ignoreRuleKey(target))

			continue
		}

		// the entry exists but doesn't have our manager yet, so it is appended and recorded as added by the downscaler
		if !slices.Contains(a.Spec.IgnoreDifferences[index].ManagedFieldsManagers, goKubeDownscalerFieldManager) {
			a.Spec.IgnoreDifferences[index].ManagedFieldsManagers = append(
				a.Spec.IgnoreDifferences[index].ManagedFieldsManagers,
				goKubeDownscalerFieldManager,
			)
			added = append(added, ignoreRuleKey(target))
		}
	}

	if len(added) > 0 {
		if a.Annotations == nil {
			a.Annotations = map[string]string{}
		}

		a.Annotations[annotationGitopsManagerAdded] = strings.Join(added, ",")
	}
}

func splitAnnotationList(value string) []string {
	if value == "" {
		return nil
	}

	return strings.Split(value, ",")
}

// Copy creates a deep copy of the Application that keeps the applications:gitops wrapper.
func (a *applicationGitops) Copy() (Workload, error) {
	if a.Application == nil {
		return nil, newNilUnderlyingObjectError(a.Kind)
	}

	return &suspendScaledWorkload{&applicationGitops{application: &application{a.DeepCopy()}, targets: a.targets}}, nil
}

// GenerateJSONDiff compares two applications:gitops workloads.
func (a *applicationGitops) GenerateJSONDiff(workloadCopy Workload) (jsondiff.Patch, error) {
	unwrapped, err := unwrapGitopsCopy(workloadCopy)
	if err != nil {
		return nil, err
	}

	return a.application.GenerateJSONDiff(unwrapped)
}

// GeneratePatchDiff generates the server-side apply patch for two applications:gitops workloads.
func (a *applicationGitops) GeneratePatchDiff(workloadCopy Workload) ([]byte, error) {
	unwrapped, err := unwrapGitopsCopy(workloadCopy)
	if err != nil {
		return nil, err
	}

	return a.application.GeneratePatchDiff(unwrapped)
}

// unwrapGitopsCopy converts a workload wrapping an applicationGitops into one wrapping the plain application,
// which is the type the shared diff functions expect.
//
//nolint:varnamelen //they don't harm in this context
func unwrapGitopsCopy(workload Workload) (Workload, error) {
	ssw, ok := workload.(*suspendScaledWorkload)
	if !ok {
		return nil, newExpectTypeGotTypeError((*suspendScaledWorkload)(nil), workload)
	}

	gitops, ok := ssw.suspendScaledResource.(*applicationGitops)
	if !ok {
		return nil, newExpectTypeGotTypeError((*applicationGitops)(nil), ssw.suspendScaledResource)
	}

	return &suspendScaledWorkload{gitops.application}, nil
}

// addRespectIgnoreDifferences makes Argo CD skip the ignored fields when syncing, not only when diffing.
// Without it a sync would revert the changes of the downscaler. If the user already set the option it is left alone.
func addRespectIgnoreDifferences(app *argocd.Application) {
	if app.Spec.SyncPolicy == nil {
		app.Spec.SyncPolicy = &argocd.SyncPolicy{}
	}

	if app.Spec.SyncPolicy.SyncOptions.HasOption(syncOptionRespectIgnoreDifferences) {
		return
	}

	app.Spec.SyncPolicy.SyncOptions = app.Spec.SyncPolicy.SyncOptions.AddOption(syncOptionRespectIgnoreDifferences)

	if app.Annotations == nil {
		app.Annotations = map[string]string{}
	}

	app.Annotations[annotationRespectIgnoreDifferencesAdded] = "true"
}

// removeRespectIgnoreDifferences removes the sync option again, but only if the downscaler added it.
func removeRespectIgnoreDifferences(app *argocd.Application) {
	if _, added := app.Annotations[annotationRespectIgnoreDifferencesAdded]; !added {
		return
	}

	delete(app.Annotations, annotationRespectIgnoreDifferencesAdded)

	if app.Spec.SyncPolicy == nil {
		return
	}

	app.Spec.SyncPolicy.SyncOptions = app.Spec.SyncPolicy.SyncOptions.RemoveOption(syncOptionRespectIgnoreDifferences)
	if len(app.Spec.SyncPolicy.SyncOptions) == 0 {
		app.Spec.SyncPolicy.SyncOptions = nil
	}
}

// restoreGitopsSettings reverts everything the applications:gitops scaler changed on the Application spec.
func restoreGitopsSettings(app *argocd.Application) {
	removeGitopsManager(app)
	removeRespectIgnoreDifferences(app)
}

// removeGitopsManager removes the gokubedownscaler manager the downscaler added from ignoreDifferences and drops
// entries left without any rule. A manager the user added themselves is kept.
func removeGitopsManager(app *argocd.Application) {
	added := splitAnnotationList(app.Annotations[annotationGitopsManagerAdded])
	delete(app.Annotations, annotationGitopsManagerAdded)

	remaining := make(argocd.IgnoreDifferences, 0, len(app.Spec.IgnoreDifferences))
	for i := range app.Spec.IgnoreDifferences {
		entry := app.Spec.IgnoreDifferences[i]
		if slices.Contains(added, entry.Group+"/"+entry.Kind) {
			entry.ManagedFieldsManagers = slices.DeleteFunc(entry.ManagedFieldsManagers, func(manager string) bool {
				return manager == goKubeDownscalerFieldManager
			})
		}

		if len(entry.ManagedFieldsManagers) == 0 {
			entry.ManagedFieldsManagers = nil
		}

		if entry.ManagedFieldsManagers == nil && len(entry.JSONPointers) == 0 && len(entry.JQPathExpressions) == 0 {
			continue
		}

		remaining = append(remaining, entry)
	}

	if len(remaining) == 0 {
		app.Spec.IgnoreDifferences = nil

		return
	}

	app.Spec.IgnoreDifferences = remaining
}

// hasGitopsIgnoreDifference reports whether gokubedownscaler is registered as a managed fields manager.
func hasGitopsIgnoreDifference(app *argocd.Application) bool {
	if app == nil {
		return false
	}

	for i := range app.Spec.IgnoreDifferences {
		if slices.Contains(app.Spec.IgnoreDifferences[i].ManagedFieldsManagers, goKubeDownscalerFieldManager) {
			return true
		}
	}

	return false
}

// isScaledByGitops reports whether the Application was scaled down by this downscaler through ignoreDifferences.
// The manager alone is not enough, since users can add it themselves; the original-replicas annotation proves ownership.
func isScaledByGitops(app *argocd.Application) bool {
	_, hasOriginalReplicas := app.Annotations[annotationOriginalReplicas]

	return hasOriginalReplicas && hasGitopsIgnoreDifference(app)
}

// isScaledBySelfHeal reports whether the Application was scaled down through selfHeal and not through ignoreDifferences.
func isScaledBySelfHeal(app *argocd.Application) bool {
	_, hasOriginalReplicas := app.Annotations[annotationOriginalReplicas]

	return hasOriginalReplicas && isSelfHealOff(app) && !hasGitopsIgnoreDifference(app)
}
