package scalable

import (
	"slices"
	"sync/atomic"
)

const (
	specReplicasPath = "spec.replicas"
	specSuspendPath  = "spec.suspend"
	specTypePath     = "spec.type"
)

// ScalingTarget describes a resource kind that the applications:gitops scaler adds to ignoreDifferences,
// together with the paths that can be scaled for it (more than one if the resource scales in several ways).
type ScalingTarget struct {
	Group        string
	Kind         string
	ScalingPaths []string
}

// gitopsTargetsByResource maps every included resource name to the kind it represents and how it is scaled.
//
// nolint: goconst // this is a static mapping of resources to their scaling targets
func gitopsTargetsByResource() map[string]ScalingTarget {
	return map[string]ScalingTarget{
		"deployments":              {Group: appsGroup, Kind: deploymentKind, ScalingPaths: []string{specReplicasPath}},
		"statefulsets":             {Group: appsGroup, Kind: statefulSetKind, ScalingPaths: []string{specReplicasPath}},
		"daemonsets":               {Group: appsGroup, Kind: daemonSetKind, ScalingPaths: []string{"spec.template.spec.nodeSelector"}},
		"cronjobs":                 {Group: "batch", Kind: cronJobKind, ScalingPaths: []string{specSuspendPath}},
		"jobs":                     {Group: "batch", Kind: jobKind, ScalingPaths: []string{specSuspendPath}},
		"horizontalpodautoscalers": {Group: "autoscaling", Kind: horizontalPodAutoscalerKind, ScalingPaths: []string{"spec.minReplicas"}},
		"rollouts":                 {Group: "argoproj.io", Kind: rolloutKind, ScalingPaths: []string{specReplicasPath}},
		"stacks":                   {Group: "zalando.org", Kind: stackKind, ScalingPaths: []string{specReplicasPath}},
		"prometheuses":             {Group: "monitoring.coreos.com", Kind: prometheusKind, ScalingPaths: []string{specReplicasPath}},
		"clonesets":                {Group: kruiseGroup, Kind: cloneSetKind, ScalingPaths: []string{specReplicasPath}},
		"advancedstatefulsets":     {Group: kruiseGroup, Kind: statefulSetKind, ScalingPaths: []string{specReplicasPath}},
		"postgresqls":              {Group: "acid.zalan.do", Kind: postgresqlKind, ScalingPaths: []string{"spec.numberOfInstances"}},
		"helmreleases":             {Group: "helm.toolkit.fluxcd.io", Kind: helmReleaseKind, ScalingPaths: []string{specSuspendPath}},
		"kustomizations":           {Group: "kustomize.toolkit.fluxcd.io", Kind: kustomizationKind, ScalingPaths: []string{specSuspendPath}},
		"scaledobjects":            {Group: "keda.sh", Kind: scaledObjectKind, ScalingPaths: []string{"metadata.annotations"}},
		"autoscalingrunnersets":    {Group: "actions.github.com", Kind: autoscalingRunnerSetKind, ScalingPaths: []string{"spec.minRunners"}},
		"services":                 {Group: "", Kind: serviceKind, ScalingPaths: []string{specTypePath}},
		"awsnlbservices":           {Group: "", Kind: serviceKind, ScalingPaths: []string{specTypePath}},
		"awselbservices":           {Group: "", Kind: serviceKind, ScalingPaths: []string{specTypePath}},
		"ingresses":                {Group: "networking.k8s.io", Kind: ingressKind, ScalingPaths: []string{"spec.ingressClassName"}},
		"gateways":                 {Group: "gateway.networking.k8s.io", Kind: gatewayKind, ScalingPaths: []string{"spec.gatewayClassName"}},
		"poddisruptionbudgets": {
			Group:        "policy",
			Kind:         podDisruptionBudgetKind,
			ScalingPaths: []string{"spec.minAvailable", "spec.maxUnavailable"},
		},
		"mongodbcommunities": {Group: mongoDBCommunityGroup, Kind: mongoDBCommunityKind, ScalingPaths: []string{"spec.members"}},
		"cnpgclusters":       {Group: cnpgGroup, Kind: cnpgClusterKind, ScalingPaths: []string{"metadata.annotations"}},
		"mariadbs":           {Group: mariaDBGroup, Kind: mariaDBKind, ScalingPaths: []string{specReplicasPath}},
		"kafkaconnects":      {Group: kafkaStrimziGroup, Kind: kafkaConnectKind, ScalingPaths: []string{specReplicasPath}},
		"kafkamirrormaker2s": {Group: kafkaStrimziGroup, Kind: kafkaMirrorMaker2Kind, ScalingPaths: []string{specReplicasPath}},
		"kafkabridges":       {Group: kafkaStrimziGroup, Kind: kafkaBridgeKind, ScalingPaths: []string{specReplicasPath}},
		"kruisestatefulsets": {Group: kruiseGroup, Kind: statefulSetKind, ScalingPaths: []string{specReplicasPath}},
		"advancedcronjobs":   {Group: kruiseGroup, Kind: advancedCronJobKind, ScalingPaths: []string{"spec.paused"}},
		"advanceddaemonsets": {Group: kruiseGroup, Kind: daemonSetKind, ScalingPaths: []string{"spec.template.spec.nodeSelector"}},
		"broadcastjobs":      {Group: kruiseGroup, Kind: broadcastJobKind, ScalingPaths: []string{"spec.paused"}},
		"imagepulljobs":      {Group: kruiseGroup, Kind: "ImagePullJob", ScalingPaths: []string{"spec.parallelism"}},
	}
}

// gitopsConfig is an immutable snapshot of the gitops scaling configuration.
type gitopsConfig struct {
	targets             []ScalingTarget
	applicationsEnabled bool
	helmReleasesEnabled bool
}

// gitopsTargetRegistry holds the current configuration, it is replaced atomically on every init.
// nolint: gochecknoglobals // this is a static mapping of resources to their scaling targets
var gitopsTargetRegistry atomic.Pointer[gitopsConfig]

// scalingTargetsFromResources returns the unique targets for the included resources, in the order given.
// Resources without a known gitops target are skipped.
func scalingTargetsFromResources(includeResources []string) []ScalingTarget {
	type targetKey struct{ group, kind string }

	targetsByResource := gitopsTargetsByResource()
	seen := make(map[targetKey]struct{}, len(includeResources))
	targets := make([]ScalingTarget, 0, len(includeResources))

	for _, resource := range includeResources {
		target, ok := targetsByResource[resource]
		if !ok {
			continue
		}

		key := targetKey{group: target.Group, kind: target.Kind}
		if _, duplicate := seen[key]; duplicate {
			continue
		}

		seen[key] = struct{}{}

		targets = append(targets, target)
	}

	return targets
}

// InitGitopsScalingTargets computes the ignoreDifferences targets from the included resources.
// Calling it again replaces the previous configuration.
func InitGitopsScalingTargets(includeResources []string) {
	storeGitopsConfig(&gitopsConfig{
		targets:             scalingTargetsFromResources(includeResources),
		applicationsEnabled: slices.Contains(includeResources, "applications:gitops"),
		helmReleasesEnabled: slices.Contains(includeResources, "helmreleases:gitops"),
	})
}

func storeGitopsConfig(config *gitopsConfig) {
	gitopsTargetRegistry.Store(config)
}

// gitopsScalingTargets returns the targets computed by InitGitopsScalingTargets.
func gitopsScalingTargets() []ScalingTarget {
	if config := gitopsTargetRegistry.Load(); config != nil {
		return config.targets
	}

	return nil
}

// applicationsGitopsEnabled reports whether the applications:gitops resource was included on init.
func applicationsGitopsEnabled() bool {
	config := gitopsTargetRegistry.Load()

	return config != nil && config.applicationsEnabled
}

// helmReleasesGitopsEnabled reports whether the helmreleases:gitops resource was included on init.
func helmReleasesGitopsEnabled() bool {
	config := gitopsTargetRegistry.Load()

	return config != nil && config.helmReleasesEnabled
}

// allGitopsTargets returns the unique targets of every resource with a gitops target, regardless of the included resources.
// Resuming uses it to find ignore rules left behind by an earlier configuration.
func allGitopsTargets() []ScalingTarget {
	targetsByResource := gitopsTargetsByResource()

	resources := make([]string, 0, len(targetsByResource))
	for resource := range targetsByResource {
		resources = append(resources, resource)
	}

	return scalingTargetsFromResources(resources)
}
