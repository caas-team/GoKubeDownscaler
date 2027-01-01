package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/caas-team/gokubedownscaler/internal/api/kubernetes"
	"github.com/caas-team/gokubedownscaler/internal/pkg/policy"
	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
)

// downscalePolicies holds the DownscalePolicies used during a single scan.
type downscalePolicies struct {
	enabled     bool
	err         error
	byNamespace map[string][]*policy.Policy
	tracker     *policy.Tracker
}

// loadDownscalePolicies gets the DownscalePolicies for the current scan, if the feature is enabled.
// Policies in excluded namespaces are ignored.
func loadDownscalePolicies(
	client kubernetes.Client,
	config *runtimeConfiguration,
	namespaceScopes map[string]*values.NamespaceScope,
	ctx context.Context,
) *downscalePolicies {
	if !config.DownscalePolicyEnabled {
		return &downscalePolicies{enabled: false}
	}

	policies, err := client.GetDownscalePolicies(config.IncludeNamespaces, ctx)
	if err != nil {
		slog.Error("failed to get downscale policies, skipping all workloads for this scan", "error", err)

		return &downscalePolicies{enabled: true, err: err}
	}

	policiesByNamespace := make(map[string][]*policy.Policy)
	included := make([]*policy.Policy, 0, len(policies))

	for _, downscalePolicy := range policies {
		namespace := downscalePolicy.Object.Namespace

		var namespaceLabels map[string]string
		if namespaceScope := namespaceScopes[namespace]; namespaceScope != nil {
			namespaceLabels = namespaceScope.Labels
		}

		// a namespace that is explicitly included is never excluded
		if !slices.Contains(config.IncludeNamespaces, namespace) &&
			config.ExcludeNamespaces.IsExcluded(namespace, namespaceLabels) {
			continue
		}

		if !downscalePolicy.Valid() {
			slog.Warn(
				"downscale policy is invalid and will not be applied",
				"downscalePolicy", downscalePolicy.Object.Name,
				"namespace", downscalePolicy.Object.Namespace,
				"error", downscalePolicy.Err,
			)
		}

		policiesByNamespace[downscalePolicy.Object.Namespace] = append(policiesByNamespace[downscalePolicy.Object.Namespace], downscalePolicy)
		included = append(included, downscalePolicy)
	}

	slog.Debug("loaded downscale policies", "amount", len(included))

	return &downscalePolicies{
		enabled:     true,
		byNamespace: policiesByNamespace,
		tracker:     policy.NewTracker(included),
	}
}

// getPolicyScopeForWorkload gets the DownscalePolicy scope of the workload and records which policy was applied to it.
// If no policy applies, an empty scope is returned.
func (d *downscalePolicies) getPolicyScopeForWorkload(
	workload scalable.Workload,
	logger *slog.Logger,
) (*values.Scope, *slog.Logger, error) {
	if d == nil || !d.enabled {
		return values.NewScope(), logger, nil
	}

	if d.err != nil {
		return nil, logger, fmt.Errorf("failed to get downscale policies: %w", d.err)
	}

	winner, losers := policy.FindApplicable(d.byNamespace[workload.GetNamespace()], workload)
	if winner == nil {
		return values.NewScope(), logger, nil
	}

	d.tracker.Record(winner, losers, policy.WorkloadFromTarget(workload))

	logger = logger.With("downscalePolicy", winner.Object.Name)

	for _, loser := range losers {
		logger.Debug("downscale policy lost against an older policy", "conflictingPolicy", loser.Object.Name)
	}

	return winner.Scope, logger, nil
}

// updateStatuses writes the status of all policies whose status changed during the scan.
func (d *downscalePolicies) updateStatuses(client kubernetes.Client, ctx context.Context) {
	if d == nil || !d.enabled || d.err != nil {
		return
	}

	for _, update := range d.tracker.PendingUpdates() {
		err := client.UpdateDownscalePolicyStatus(update, ctx)
		if err != nil {
			slog.Error(
				"failed to update downscale policy status",
				"downscalePolicy", update.Policy.Object.Name,
				"namespace", update.Policy.Object.Namespace,
				"error", err,
			)
		}
	}
}
