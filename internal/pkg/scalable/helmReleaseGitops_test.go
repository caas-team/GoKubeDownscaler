package scalable

import (
	"slices"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newHelmReleaseGitopsTestRelease(driftDetection *helmv2.DriftDetection, annotated bool) *helmReleaseGitops {
	release := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "release", Namespace: "default"},
		Spec:       helmv2.HelmReleaseSpec{DriftDetection: driftDetection},
	}

	if annotated {
		release.Annotations = map[string]string{annotationOriginalReplicas: "false"}
	}

	return &helmReleaseGitops{
		helmRelease: &helmRelease{release},
		targets: []ScalingTarget{
			{Group: appsGroup, Kind: deploymentKind, ScalingPaths: []string{specReplicasPath}},
		},
	}
}

func TestHelmReleaseGitopsSetSuspendAddsAndRemovesIgnoreRules(t *testing.T) {
	t.Parallel()

	userRule := helmv2.IgnoreRule{
		Paths:  []string{"/metadata/labels"},
		Target: &kustomize.Selector{Kind: "Service"},
	}

	tests := []struct {
		name           string
		initial        *helmv2.DriftDetection
		suspend        bool
		wantIgnore     int
		wantNilDrift   bool
		wantOwnedRules bool
	}{
		{
			name:           "suspend adds the rule for the target",
			initial:        nil,
			suspend:        true,
			wantIgnore:     1,
			wantOwnedRules: true,
		},
		{
			name:           "suspend keeps user rules and adds the target rule",
			initial:        &helmv2.DriftDetection{Ignore: []helmv2.IgnoreRule{userRule}},
			suspend:        true,
			wantIgnore:     2,
			wantOwnedRules: true,
		},
		{
			name:           "resume keeps user rules",
			initial:        &helmv2.DriftDetection{Mode: helmv2.DriftDetectionEnabled, Ignore: []helmv2.IgnoreRule{userRule}},
			suspend:        false,
			wantIgnore:     1,
			wantOwnedRules: false,
		},
		{
			name:         "resume drops an empty driftDetection",
			initial:      &helmv2.DriftDetection{},
			suspend:      false,
			wantNilDrift: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			release := newHelmReleaseGitopsTestRelease(test.initial, false)
			release.setSuspend(test.suspend)

			drift := release.Spec.DriftDetection
			if test.wantNilDrift {
				if drift != nil {
					t.Fatalf("expected driftDetection to be removed, got %+v", drift)
				}

				return
			}

			if len(drift.Ignore) != test.wantIgnore {
				t.Fatalf("expected %d ignore rules, got %d: %+v", test.wantIgnore, len(drift.Ignore), drift.Ignore)
			}

			if owned := hasOwnedIgnoreRule(release.HelmRelease, release.targets); owned != test.wantOwnedRules {
				t.Fatalf("expected owned rules %t, got %t", test.wantOwnedRules, owned)
			}
		})
	}
}

func TestHelmReleaseGitopsRemovesOnlyAddedRules(t *testing.T) {
	t.Parallel()

	sameAsTarget := helmv2.IgnoreRule{
		Paths:  []string{"/spec/replicas"},
		Target: &kustomize.Selector{Group: appsGroup, Kind: deploymentKind},
	}
	otherUser := helmv2.IgnoreRule{
		Paths:  []string{"/metadata/labels"},
		Target: &kustomize.Selector{Kind: "Service"},
	}

	tests := []struct {
		name      string
		initial   *helmv2.DriftDetection
		wantRules int
	}{
		{
			name:      "suspend then resume removes the added rule",
			initial:   nil,
			wantRules: 0,
		},
		{
			name:      "user rule identical to the target is kept",
			initial:   &helmv2.DriftDetection{Ignore: []helmv2.IgnoreRule{sameAsTarget}},
			wantRules: 1,
		},
		{
			name:      "user rule for another target is kept",
			initial:   &helmv2.DriftDetection{Ignore: []helmv2.IgnoreRule{otherUser}},
			wantRules: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			release := newHelmReleaseGitopsTestRelease(test.initial, false)
			release.setSuspend(true)
			release.setSuspend(false)

			if _, marked := release.Annotations[annotationDriftIgnoreAdded]; marked {
				t.Fatal("expected the added-rules annotation to be removed on resume")
			}

			if test.initial == nil {
				if release.Spec.DriftDetection != nil {
					t.Fatalf("expected driftDetection to be dropped, got %+v", release.Spec.DriftDetection)
				}

				return
			}

			if got := len(release.Spec.DriftDetection.Ignore); got != test.wantRules {
				t.Fatalf("expected %d rules, got %d: %+v", test.wantRules, got, release.Spec.DriftDetection.Ignore)
			}
		})
	}
}

func TestHelmReleaseGitopsSetSuspendRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		targets      []ScalingTarget
		suspendCalls []bool
		wantRules    int
		wantPaths    []string
		wantKind     string
	}{
		{
			name:         "scaling paths are converted to JSON pointers",
			targets:      []ScalingTarget{{Group: appsGroup, Kind: daemonSetKind, ScalingPaths: []string{"spec.template.spec.nodeSelector"}}},
			suspendCalls: []bool{true},
			wantRules:    1,
			wantPaths:    []string{"/spec/template/spec/nodeSelector"},
			wantKind:     daemonSetKind,
		},
		{
			name:         "suspending twice does not duplicate the rule",
			targets:      []ScalingTarget{{Group: appsGroup, Kind: deploymentKind, ScalingPaths: []string{specReplicasPath}}},
			suspendCalls: []bool{true, true},
			wantRules:    1,
			wantPaths:    []string{"/spec/replicas"},
			wantKind:     deploymentKind,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			release := newHelmReleaseGitopsTestRelease(nil, false)
			release.targets = test.targets

			for _, suspend := range test.suspendCalls {
				release.setSuspend(suspend)
			}

			ignore := release.Spec.DriftDetection.Ignore
			if len(ignore) != test.wantRules {
				t.Fatalf("expected %d rules, got %d: %+v", test.wantRules, len(ignore), ignore)
			}

			rule := ignore[0]
			if !slices.Equal(rule.Paths, test.wantPaths) {
				t.Fatalf("unexpected paths %v, want %v", rule.Paths, test.wantPaths)
			}

			if rule.Target == nil || rule.Target.Group != appsGroup || rule.Target.Kind != test.wantKind {
				t.Fatalf("unexpected target %+v", rule.Target)
			}
		})
	}
}

func TestIsScaledByHelmReleaseGitops(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		annotated bool
		suspended bool
		want      bool
	}{
		{name: "annotated with owned rules is scaled", annotated: true, suspended: true, want: true},
		{name: "owned rules without annotation are not scaled", annotated: false, suspended: true, want: false},
		{name: "annotation without owned rules is not scaled", annotated: true, suspended: false, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			release := newHelmReleaseGitopsTestRelease(nil, test.annotated)
			if test.suspended {
				release.setSuspend(true)
			}

			currentValue, _ := release.getSuspend()
			if got := currentValue == values.BooleanReplicas(true); got != test.want {
				t.Fatalf("expected scaled %t, got %t", test.want, got)
			}
		})
	}
}

func TestHelmReleaseGitopsTargetsExcludeHelmRelease(t *testing.T) {
	t.Parallel()

	helmReleaseTarget := ScalingTarget{Group: helmv2.GroupVersion.Group, Kind: helmReleaseKind, ScalingPaths: []string{specSuspendPath}}
	deploymentTarget := ScalingTarget{Group: appsGroup, Kind: deploymentKind, ScalingPaths: []string{specReplicasPath}}

	tests := []struct {
		name  string
		input []ScalingTarget
		want  []string
	}{
		{
			name:  "helmrelease target is excluded",
			input: []ScalingTarget{helmReleaseTarget, deploymentTarget},
			want:  []string{deploymentKind},
		},
		{
			name:  "only helmrelease target yields no targets",
			input: []ScalingTarget{helmReleaseTarget},
			want:  nil,
		},
		{
			name:  "targets without helmrelease are kept",
			input: []ScalingTarget{deploymentTarget},
			want:  []string{deploymentKind},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			inputLen := len(test.input)

			got := helmReleaseGitopsTargets(test.input)

			kinds := make([]string, 0, len(got))
			for _, target := range got {
				kinds = append(kinds, target.Kind)
			}

			if !slices.Equal(kinds, test.want) {
				t.Fatalf("expected kinds %v, got %v", test.want, kinds)
			}

			if len(test.input) != inputLen {
				t.Fatal("helmReleaseGitopsTargets must not modify its input")
			}
		})
	}
}
