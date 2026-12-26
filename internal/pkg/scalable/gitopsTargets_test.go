package scalable

import (
	"reflect"
	"testing"
)

// resourcesWithoutGitopsTarget are included resources that are not ignored via ignoreDifferences.
var resourcesWithoutGitopsTarget = map[string]struct{}{
	"applications":        {},
	"applications:gitops": {},
	"helmreleases:gitops": {},
}

func TestScalingTargetsFromResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		resources []string
		want      []ScalingTarget
	}{
		{
			name:      "no resources yields no targets",
			resources: nil,
			want:      []ScalingTarget{},
		},
		{
			name:      "unknown and application resources are skipped",
			resources: []string{"unknownresources", "applications", "applications:gitops"},
			want:      []ScalingTarget{},
		},
		{
			name:      "maps a pod disruption budget to both of its scaling paths",
			resources: []string{"poddisruptionbudgets"},
			want: []ScalingTarget{
				{Group: "policy", Kind: "PodDisruptionBudget", ScalingPaths: []string{"spec.minAvailable", "spec.maxUnavailable"}},
			},
		},
		{
			name:      "maps a deployment to apps group and replicas path",
			resources: []string{"deployments"},
			want:      []ScalingTarget{{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}}},
		},
		{
			name:      "maps cronjobs and jobs to batch group with suspend path",
			resources: []string{"cronjobs", "jobs"},
			want: []ScalingTarget{
				{Group: "batch", Kind: "CronJob", ScalingPaths: []string{"spec.suspend"}},
				{Group: "batch", Kind: "Job", ScalingPaths: []string{"spec.suspend"}},
			},
		},
		{
			name:      "deduplicates repeated resources",
			resources: []string{"deployments", "statefulsets", "deployments"},
			want: []ScalingTarget{
				{Group: "apps", Kind: "Deployment", ScalingPaths: []string{"spec.replicas"}},
				{Group: "apps", Kind: "StatefulSet", ScalingPaths: []string{"spec.replicas"}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := scalingTargetsFromResources(test.resources)

			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("scalingTargetsFromResources() = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestEveryResourceHasGitopsTarget(t *testing.T) {
	t.Parallel()

	for resource := range resourceFuncMap() {
		if _, skipped := resourcesWithoutGitopsTarget[resource]; skipped {
			continue
		}

		t.Run(resource, func(t *testing.T) {
			t.Parallel()

			target, ok := gitopsTargetsByResource()[resource]
			if !ok {
				t.Fatalf("resource %q has no gitops target", resource)
			}

			if target.Kind == "" || len(target.ScalingPaths) == 0 {
				t.Errorf("resource %q has an incomplete target: %+v", resource, target)
			}
		})
	}
}
