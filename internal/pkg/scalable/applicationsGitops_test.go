package scalable

import (
	"reflect"
	"slices"
	"testing"

	argocd "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func newGitopsTestApp(ignoreDifferences argocd.IgnoreDifferences, targets []ScalingTarget) *applicationGitops {
	app := &argocd.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "argocd"},
		Spec:       argocd.ApplicationSpec{IgnoreDifferences: ignoreDifferences},
	}

	return &applicationGitops{application: &application{app}, targets: targets}
}

func TestApplicationGitopsSetSuspend(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		targets         []ScalingTarget
		ignoreDiffs     argocd.IgnoreDifferences
		wantIgnoreDiffs argocd.IgnoreDifferences
	}{
		{
			name: "adds one entry per included group and kind",
			targets: []ScalingTarget{
				{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}},
				{Group: "", Kind: "Service"},
			},
			wantIgnoreDiffs: argocd.IgnoreDifferences{
				{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
				{Kind: "Service", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
			},
		},
		{
			name:    "appends manager to existing user entry",
			targets: []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}},
			ignoreDiffs: argocd.IgnoreDifferences{
				{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{"user-manager"}, JSONPointers: []string{"/spec/replicas"}},
			},
			wantIgnoreDiffs: argocd.IgnoreDifferences{
				{
					Group:                 "apps",
					Kind:                  "Deployment",
					ManagedFieldsManagers: []string{"user-manager", goKubeDownscalerFieldManager},
					JSONPointers:          []string{"/spec/replicas"},
				},
			},
		},
		{
			name:    "keeps entry unchanged when manager is already registered",
			targets: []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}},
			ignoreDiffs: argocd.IgnoreDifferences{
				{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
			},
			wantIgnoreDiffs: argocd.IgnoreDifferences{
				{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
			},
		},
		{
			name:    "no targets leaves ignoreDifferences empty",
			targets: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := newGitopsTestApp(test.ignoreDiffs, test.targets)

			app.setSuspend(true)

			if !reflect.DeepEqual(app.Spec.IgnoreDifferences, test.wantIgnoreDiffs) {
				t.Fatalf("ignoreDifferences = %+v, want %+v", app.Spec.IgnoreDifferences, test.wantIgnoreDiffs)
			}
		})
	}
}

func TestApplicationGitopsRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		targets     []ScalingTarget
		ignoreDiffs argocd.IgnoreDifferences
	}{
		{
			name:    "suspend then resume restores empty ignoreDifferences",
			targets: []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}},
		},
		{
			name:    "suspend then resume keeps user rules",
			targets: []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}},
			ignoreDiffs: argocd.IgnoreDifferences{
				{Group: "apps", Kind: "Deployment", JSONPointers: []string{"/spec/replicas"}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := newGitopsTestApp(test.ignoreDiffs, test.targets)
			before := slices.Clone(test.ignoreDiffs)

			app.setSuspend(true)
			app.setSuspend(false)

			if !reflect.DeepEqual(app.Spec.IgnoreDifferences, before) {
				t.Fatalf("after round trip ignoreDifferences = %+v, want %+v", app.Spec.IgnoreDifferences, before)
			}
		})
	}
}

func TestApplicationGitopsAndSelfHealAreExclusive(t *testing.T) {
	t.Parallel()

	gitopsEntry := argocd.IgnoreDifferences{
		{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
	}

	tests := []struct {
		name         string
		ignoreDiffs  argocd.IgnoreDifferences
		annotations  map[string]string
		selfHeal     *bool
		wantSelfHeal bool
		wantGitops   bool
	}{
		{
			name: "plain application is neither selfHeal nor gitops scaled",
		},
		{
			name:         "selfHeal scaled application is not gitops",
			annotations:  map[string]string{annotationOriginalReplicas: "1"},
			wantSelfHeal: true,
		},
		{
			name:        "gitops scaled application with original replicas is not selfHeal",
			ignoreDiffs: gitopsEntry,
			annotations: map[string]string{annotationOriginalReplicas: "1"},
			wantGitops:  true,
		},
		{
			name:        "user-added manager without original replicas is not gitops scaled",
			ignoreDiffs: gitopsEntry,
		},
		{
			name:        "original replicas with selfHeal re-enabled is not selfHeal scaled",
			annotations: map[string]string{annotationOriginalReplicas: "1"},
			selfHeal:    ptr.To(true),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := &argocd.Application{
				ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "argocd", Annotations: test.annotations},
				Spec:       argocd.ApplicationSpec{IgnoreDifferences: test.ignoreDiffs},
			}

			if test.selfHeal != nil {
				app.Spec.SyncPolicy = &argocd.SyncPolicy{Automated: &argocd.SyncPolicyAutomated{SelfHeal: test.selfHeal}}
			}

			if got := isScaledBySelfHeal(app); got != test.wantSelfHeal {
				t.Fatalf("isScaledBySelfHeal() = %v, want %v", got, test.wantSelfHeal)
			}

			if got := isScaledByGitops(app); got != test.wantGitops {
				t.Fatalf("isScaledByGitops() = %v, want %v", got, test.wantGitops)
			}
		})
	}
}

func TestApplicationModeSwitchMigratesLeftovers(t *testing.T) {
	t.Parallel()

	gitopsEntry := func() argocd.IgnoreDifferences {
		return argocd.IgnoreDifferences{
			{Group: "apps", Kind: "Deployment", ManagedFieldsManagers: []string{goKubeDownscalerFieldManager}},
		}
	}
	newSyncPolicy := func(selfHeal bool) func() *argocd.SyncPolicy {
		return func() *argocd.SyncPolicy {
			return &argocd.SyncPolicy{Automated: &argocd.SyncPolicyAutomated{SelfHeal: ptr.To(selfHeal)}}
		}
	}
	selfHealOff := newSyncPolicy(false)
	selfHealOn := newSyncPolicy(true)

	asGitopsMode := func(app *argocd.Application) Workload {
		return &suspendScaledWorkload{&applicationGitops{application: &application{app}}}
	}
	asSelfHealMode := func(app *argocd.Application) Workload {
		return &suspendScaledWorkload{&application{app}}
	}

	tests := []struct {
		name               string
		mode               func(app *argocd.Application) Workload
		syncPolicy         func() *argocd.SyncPolicy
		ignoreDiffs        argocd.IgnoreDifferences
		scaleUp            bool
		wantUpdate         bool
		wantSelfHeal       bool
		wantGitopsManager  bool
		wantOriginalMarker bool
	}{
		{
			name:         "gitops mode restores an application left scaled down by selfHeal",
			mode:         asGitopsMode,
			syncPolicy:   selfHealOff,
			scaleUp:      true,
			wantUpdate:   true,
			wantSelfHeal: true,
		},
		{
			name:        "selfHeal mode restores an application left scaled down by gitops",
			mode:        asSelfHealMode,
			syncPolicy:  selfHealOn,
			ignoreDiffs: gitopsEntry(),
			scaleUp:     true,
			wantUpdate:  true,
			// selfHeal was never touched by gitops mode and stays enabled
			wantSelfHeal: true,
		},
		{
			name:               "gitops mode keeps a selfHeal leftover scaled down",
			mode:               asGitopsMode,
			syncPolicy:         selfHealOff,
			wantUpdate:         false,
			wantOriginalMarker: true,
		},
		{
			name:               "selfHeal mode keeps a gitops leftover scaled down",
			mode:               asSelfHealMode,
			syncPolicy:         selfHealOn,
			ignoreDiffs:        gitopsEntry(),
			wantUpdate:         false,
			wantSelfHeal:       true,
			wantGitopsManager:  true,
			wantOriginalMarker: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := &argocd.Application{
				ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "argocd"},
				Spec:       argocd.ApplicationSpec{SyncPolicy: test.syncPolicy(), IgnoreDifferences: slices.Clone(test.ignoreDiffs)},
			}
			workload := test.mode(app)
			setOriginalReplicas(values.BooleanReplicas(false), workload)

			for _, entry := range test.ignoreDiffs {
				app.Annotations[annotationGitopsManagerAdded] = entry.Group + "/" + entry.Kind
			}

			var (
				summary scalingSummary
				err     error
			)

			if test.scaleUp {
				summary, err = workload.ScaleUp(nil)
			} else {
				summary, err = workload.ScaleDown(nil, nil)
			}

			if err != nil {
				t.Fatalf("scaling returned error: %v", err)
			}

			if summary.IsUpdateNeeded != test.wantUpdate {
				t.Fatalf("IsUpdateNeeded = %v, want %v", summary.IsUpdateNeeded, test.wantUpdate)
			}

			if got := !isSelfHealOff(app); got != test.wantSelfHeal {
				t.Fatalf("selfHeal enabled = %v, want %v", got, test.wantSelfHeal)
			}

			if got := hasGitopsIgnoreDifference(app); got != test.wantGitopsManager {
				t.Fatalf("gitops manager registered = %v, want %v", got, test.wantGitopsManager)
			}

			if _, got := app.Annotations[annotationOriginalReplicas]; got != test.wantOriginalMarker {
				t.Fatalf("original replicas annotation present = %v, want %v", got, test.wantOriginalMarker)
			}
		})
	}
}

func TestParseApplicationHonoursGitopsMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		enabled    bool
		wantGitops bool
	}{
		{name: "selfHeal mode", enabled: false, wantGitops: false},
		{name: "gitops mode", enabled: true, wantGitops: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			workload := newApplicationWorkload(&argocd.Application{ObjectMeta: metav1.ObjectMeta{Name: "a"}}, test.enabled, nil)

			wrapper, ok := workload.(*suspendScaledWorkload)
			if !ok {
				t.Fatalf("unexpected workload type %T", workload)
			}

			_, isGitops := wrapper.suspendScaledResource.(*applicationGitops)
			if isGitops != test.wantGitops {
				t.Errorf("gitops wrapper = %v, want %v", isGitops, test.wantGitops)
			}
		})
	}
}

func TestApplicationGitopsRespectIgnoreDifferences(t *testing.T) {
	t.Parallel()

	deployment := []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}}

	tests := []struct {
		name            string
		targets         []ScalingTarget
		syncOptions     argocd.SyncOptions
		wantSuspended   argocd.SyncOptions
		wantAnnotation  bool
		wantAfterResume argocd.SyncOptions
	}{
		{
			name:            "adds the option when missing and removes it on resume",
			targets:         deployment,
			wantSuspended:   argocd.SyncOptions{syncOptionRespectIgnoreDifferences},
			wantAnnotation:  true,
			wantAfterResume: nil,
		},
		{
			name:            "keeps other sync options in both directions",
			targets:         deployment,
			syncOptions:     argocd.SyncOptions{"CreateNamespace=true"},
			wantSuspended:   argocd.SyncOptions{"CreateNamespace=true", syncOptionRespectIgnoreDifferences},
			wantAnnotation:  true,
			wantAfterResume: argocd.SyncOptions{"CreateNamespace=true"},
		},
		{
			name:            "leaves an option set by the user untouched",
			targets:         deployment,
			syncOptions:     argocd.SyncOptions{syncOptionRespectIgnoreDifferences},
			wantSuspended:   argocd.SyncOptions{syncOptionRespectIgnoreDifferences},
			wantAnnotation:  false,
			wantAfterResume: argocd.SyncOptions{syncOptionRespectIgnoreDifferences},
		},
		{
			name:            "does not add the option without targets",
			targets:         nil,
			wantSuspended:   nil,
			wantAnnotation:  false,
			wantAfterResume: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := newGitopsTestApp(nil, test.targets)
			app.Annotations = map[string]string{annotationOriginalReplicas: "1"}

			if test.syncOptions != nil {
				app.Spec.SyncPolicy = &argocd.SyncPolicy{SyncOptions: slices.Clone(test.syncOptions)}
			}

			app.setSuspend(true)

			if got := syncOptionsOf(app.Application); !reflect.DeepEqual(got, test.wantSuspended) {
				t.Fatalf("syncOptions after suspend = %v, want %v", got, test.wantSuspended)
			}

			_, hasAnnotation := app.Annotations[annotationRespectIgnoreDifferencesAdded]
			if hasAnnotation != test.wantAnnotation {
				t.Fatalf("added annotation present = %v, want %v", hasAnnotation, test.wantAnnotation)
			}

			app.setSuspend(false)

			if got := syncOptionsOf(app.Application); !reflect.DeepEqual(got, test.wantAfterResume) {
				t.Fatalf("syncOptions after resume = %v, want %v", got, test.wantAfterResume)
			}

			if _, left := app.Annotations[annotationRespectIgnoreDifferencesAdded]; left {
				t.Fatalf("added annotation must be removed on resume")
			}
		})
	}
}

func syncOptionsOf(app *argocd.Application) argocd.SyncOptions {
	if app.Spec.SyncPolicy == nil || len(app.Spec.SyncPolicy.SyncOptions) == 0 {
		return nil
	}

	return app.Spec.SyncPolicy.SyncOptions
}
