package util

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// CommonRuntimeConfiguration contains fields shared among different runtime configurations.
type CommonRuntimeConfiguration struct {
	// DryRun sets if the downscaler should take actions or just print them out.
	DryRun bool
	// Debug sets if debug information should be printed.
	Debug bool
	// IncludeNamespaces sets the list of namespaces to restrict the downscaler to.
	IncludeNamespaces []string
	// IncludeResources sets the list of resources to restrict the downscaler to.
	IncludeResources []string
	// ExcludeNamespaces sets the namespaces (by name or label selector) to ignore while downscaling.
	ExcludeNamespaces ExcludeNamespaceFilter
	// ExcludeWorkloads sets the workloads (by name or label selector) to ignore while downscaling.
	ExcludeWorkloads ExcludeWorkloadFilter
	// IncludeLabels sets the list of labels workloads have to match one of to be scaled.
	IncludeLabels RegexList
	// TimeAnnotation sets the annotation used for grace-period instead of creation time.
	TimeAnnotation string
	// MetricsEnabled sets if Prometheus metrics should be exposed.
	MetricsEnabled bool
	// JsonLogs sets logs in json format
	JsonLogs bool
	// Qps sets the maximum QPS to use while communicating with the Kubernetes API.
	Qps float64
	// Burst sets the maximum burst to use while communicating with the Kubernetes API.
	Burst int
	// Timeout sets the timeout for Kubernetes API requests.
	Timeout int
	// ServerSidePatching sets if the downscaler should use patching for workloads updates.
	ServerSidePatching bool
	// Kubeconfig sets an optional kubeconfig to use for testing purposes instead of the in-cluster config.
	Kubeconfig string
	// DownscalePolicyEnabled sets if DownscalePolicy resources should be used as a scope.
	DownscalePolicyEnabled bool
	// DisableWorkloadScope sets the namespaces in which the workload scope is ignored.
	DisableWorkloadScope WorkloadScopeFilter
}

func GetDefaultConfig() *CommonRuntimeConfiguration {
	return &CommonRuntimeConfiguration{
		DryRun:            false,
		Debug:             false,
		IncludeNamespaces: nil,
		IncludeResources:  []string{"deployments"},
		ExcludeNamespaces: ExcludeNamespaceFilter{
			Namespaces: RegexList{regexp.MustCompile("kube-system"), regexp.MustCompile("kube-downscaler")},
		},
		ExcludeWorkloads:       ExcludeWorkloadFilter{},
		IncludeLabels:          nil,
		TimeAnnotation:         "",
		Kubeconfig:             "",
		MetricsEnabled:         false,
		JsonLogs:               false,
		DownscalePolicyEnabled: false,
	}
}

func (c *CommonRuntimeConfiguration) ParseCommonFlags() {
	flag.BoolVar(
		&c.DryRun,
		"dry-run",
		false,
		"print actions instead of doing them. enables debug logs (default: false)",
	)
	flag.BoolVar(
		&c.Debug,
		"debug",
		false,
		"print more debug information (default: false)",
	)
	flag.Var(
		(*StringListValue)(&c.IncludeNamespaces),
		"namespace",
		"restrict the downscaler to the specified namespaces (default: all)",
	)
	flag.Var(
		(*StringListValue)(&c.IncludeResources),
		"include-resources",
		"restricts the downscaler to the specified resource types (default: deployments)",
	)
	flag.Var(
		&c.ExcludeNamespaces.Namespaces,
		"exclude-namespaces",
		"exclude namespaces from being scaled (default: kube-system,kube-downscaler)",
	)
	flag.Var(
		&c.ExcludeNamespaces.NamespaceSelector,
		"exclude-namespaces-selector",
		"exclude namespaces matching this label selector from being scaled (optional)",
	)
	flag.Var(
		&c.ExcludeWorkloads.Workloads,
		"exclude-deployments",
		"exclude deployments from being scaled (optional)",
	)
	flag.Var(
		&c.ExcludeWorkloads.WorkloadSelector,
		"exclude-deployments-selector",
		"exclude deployments matching this label selector from being scaled (optional)",
	)
	flag.Var(
		&c.IncludeLabels,
		"matching-labels",
		"restricts the downscaler to workloads with these labels (default: all)",
	)
	flag.StringVar(
		&c.TimeAnnotation,
		"deployment-time-annotation",
		"",
		"the annotation to use instead of creation time for grace period (optional)",
	)
	flag.BoolVar(
		&c.MetricsEnabled,
		"metrics",
		false,
		"expose Prometheus metrics (default: false)",
	)
	flag.Float64Var(
		&c.Qps,
		"qps",
		500, //nolint:mnd // downscaler default for qps
		"maximum QPS to use while communicating with the Kubernetes API (default: 500)",
	)
	flag.IntVar(
		&c.Burst,
		"burst",
		1000, //nolint:mnd // downscaler default for burst
		"maximum burst to use while communicating with the Kubernetes API (default: 1000)",
	)
	flag.IntVar(
		&c.Timeout,
		"timeout",
		30, //nolint:mnd // downscaler default for timeout
		"timeout for Kubernetes API requests in seconds (default: 30)",
	)
	flag.BoolVar(
		&c.JsonLogs,
		"json-logs",
		false,
		"sets logs in json format (default: false)",
	)
	flag.BoolVar(
		&c.ServerSidePatching,
		"server-side-patching",
		false,
		"enables server side patching for workloads updates (default: false)",
	)
	flag.BoolVar(
		&c.DownscalePolicyEnabled,
		"downscale-policy",
		false,
		"use DownscalePolicy resources as a scope between the workload and the namespace scope; requires the CRD (default: false)",
	)
	flag.Var(
		&c.DisableWorkloadScope.Namespaces,
		"disable-workload-scope-for-namespaces",
		"ignore the workload scope (workload annotations) in namespaces matching any of these regexes (optional)",
	)
	flag.Var(
		&c.DisableWorkloadScope.NamespaceSelector,
		"disable-workload-scope-for-namespaces-selector",
		"ignore the workload scope (workload annotations) in namespaces matching this label selector (optional)",
	)
	flag.StringVar(
		&c.Kubeconfig,
		"k",
		"",
		"kubeconfig to use instead of the in-cluster config (optional)",
	)
}

func (c *CommonRuntimeConfiguration) ParseConfigEnvVars() error {
	// an empty value is treated as unset, because an empty regex would match (and exclude) every namespace
	if strings.TrimSpace(os.Getenv("EXCLUDE_NAMESPACES")) != "" {
		if err := GetEnvValue("EXCLUDE_NAMESPACES", &c.ExcludeNamespaces.Namespaces); err != nil {
			return fmt.Errorf("error while getting EXCLUDE_NAMESPACES environment variable: %w", err)
		}
	}

	if err := GetEnvValue("EXCLUDE_NAMESPACES_SELECTOR", &c.ExcludeNamespaces.NamespaceSelector); err != nil {
		return fmt.Errorf("error while getting EXCLUDE_NAMESPACES_SELECTOR environment variable: %w", err)
	}

	// an empty value is treated as unset, because an empty regex would match (and exclude) every workload
	if strings.TrimSpace(os.Getenv("EXCLUDE_DEPLOYMENTS")) != "" {
		if err := GetEnvValue("EXCLUDE_DEPLOYMENTS", &c.ExcludeWorkloads.Workloads); err != nil {
			return fmt.Errorf("error while getting EXCLUDE_DEPLOYMENTS environment variable: %w", err)
		}
	}

	if err := GetEnvValue("EXCLUDE_DEPLOYMENTS_SELECTOR", &c.ExcludeWorkloads.WorkloadSelector); err != nil {
		return fmt.Errorf("error while getting EXCLUDE_DEPLOYMENTS_SELECTOR environment variable: %w", err)
	}

	// an empty value is treated as unset, because an empty regex would match (and disable the workload scope in) every namespace
	if strings.TrimSpace(os.Getenv("DISABLE_WORKLOAD_SCOPE_NAMESPACES")) != "" {
		if err := GetEnvValue("DISABLE_WORKLOAD_SCOPE_NAMESPACES", &c.DisableWorkloadScope.Namespaces); err != nil {
			return fmt.Errorf("error while getting DISABLE_WORKLOAD_SCOPE_NAMESPACES environment variable: %w", err)
		}
	}

	if err := GetEnvValue("DISABLE_WORKLOAD_SCOPE_NAMESPACE_SELECTOR", &c.DisableWorkloadScope.NamespaceSelector); err != nil {
		return fmt.Errorf("error while getting DISABLE_WORKLOAD_SCOPE_NAMESPACE_SELECTOR environment variable: %w", err)
	}

	return nil
}
