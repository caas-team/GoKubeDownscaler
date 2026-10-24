package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/caas-team/gokubedownscaler/internal/api/kubernetes"
	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/server/mux"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/component-base/metrics/legacyregistry"
)

const (
	leaseName = "downscaler-lease"
)

func main() {
	config, scopeDefault, scopeCli, scopeEnv := initComponent()

	slog.Info(
		"started downscaler",
		"config", config.String(),
		"cliScope", fmt.Sprintf("%+v", scopeCli),
		"envScope", fmt.Sprintf("%+v", scopeEnv),
	)

	slog.Debug("getting client for kubernetes")

	client, err := kubernetes.NewClient(config.Kubeconfig, config.DryRun, config.Qps, config.Burst, config.Timeout)
	if err != nil {
		slog.Error("failed to create new Kubernetes client", "error", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())

	defer cancel()

	go serveHealth()

	downscalerMetrics := initMetrics(config)

	if !config.LeaderElection {
		runWithoutLeaderElection(client, ctx, scopeDefault, scopeCli, scopeEnv, config, downscalerMetrics)
		return
	}

	runWithLeaderElection(client, cancel, ctx, scopeDefault, scopeCli, scopeEnv, config, downscalerMetrics)
}

// serveMetrics starts the metrics server for the downscaler.
func serveMetrics() {
	pathRecorderMux := mux.NewPathRecorderMux("kube-downscaler")
	metricsHandler := legacyregistry.Handler().ServeHTTP

	pathRecorderMux.HandleFunc("/metrics", func(w http.ResponseWriter, req *http.Request) {
		metricsHandler(w, req)
	})

	server := &http.Server{
		Addr:         ":8085",
		Handler:      pathRecorderMux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	err := server.ListenAndServe()
	if err != nil {
		slog.Error("failed to start metrics server", "error", err)
		os.Exit(1)
	}

	slog.Info("serving metrics on /metrics")
}

// serveHealth starts the health server for the downscaler.
func serveHealth() {
	pathRecorderMux := http.NewServeMux()

	pathRecorderMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	pathRecorderMux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := &http.Server{
		Addr:         ":8081",
		Handler:      pathRecorderMux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	err := server.ListenAndServe()
	if err != nil {
		slog.Error("failed to start health server", "error", err)
		os.Exit(1)
	}
}

// runWithLeaderElection runs the downscaler with leader election enabled.
func runWithLeaderElection(
	client kubernetes.Client,
	cancel context.CancelFunc,
	ctx context.Context,
	scopeDefault, scopeCli, scopeEnv *values.Scope,
	config *runtimeConfiguration,
	downscalerMetrics *metrics.Metrics,
) {
	lease, err := client.CreateLease(leaseName)
	if err != nil {
		slog.Error("failed to create lease", "error", err)
		os.Exit(1)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigs
		cancel()
	}()

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            lease,
		ReleaseOnCancel: true,
		LeaseDuration:   30 * time.Second,
		RenewDeadline:   20 * time.Second,
		RetryPeriod:     5 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				slog.Info("started leading")

				err = startScanning(client, ctx, scopeDefault, scopeCli, scopeEnv, config, downscalerMetrics)
				if err != nil {
					slog.Error("an error occurred while scanning workloads", "error", err)
					cancel()
				}
			},
			OnStoppedLeading: func() {
				slog.Info("stopped leading")
				cancel()
			},
			OnNewLeader: func(identity string) {
				slog.Info("new leader elected", "identity", identity)
			},
		},
	})
}

// runWithoutLeaderElection runs the downscaler without leader election enabled.
func runWithoutLeaderElection(
	client kubernetes.Client,
	ctx context.Context,
	scopeDefault, scopeCli, scopeEnv *values.Scope,
	config *runtimeConfiguration,
	downscalerMetrics *metrics.Metrics,
) {
	slog.Warn("proceeding without leader election; this could cause errors when running with multiple replicas")

	err := startScanning(client, ctx, scopeDefault, scopeCli, scopeEnv, config, downscalerMetrics)
	if err != nil {
		slog.Error("an error occurred while scanning workloads, exiting", "error", err)
		os.Exit(1)
	}
}

// startScanning periodically triggers a scan on all workloads.
func startScanning(
	client kubernetes.Client,
	ctx context.Context,
	scopeDefault, scopeCli, scopeEnv *values.Scope,
	config *runtimeConfiguration,
	downscalerMetrics *metrics.Metrics,
) error {
	slog.Info("started downscaler scanning process")

	previousNamespacesToMetrics := newNamespaceToMetrics(config)

	for {
		start := time.Now()
		currentNamespaceToMetrics := newNamespaceToMetrics(config)

		workloads, err := client.GetWorkloads(config.IncludeNamespaces, config.IncludeResources, ctx)
		if err != nil {
			return fmt.Errorf("failed to get workloads: %w", err)
		}

		scopeCandidates := scalable.FilterScopeCandidates(workloads, config.IncludeLabels, config.ExcludeNamespaces)

		namespaceScopes, errs := client.GetNamespacesScopes(scopeCandidates, ctx)
		if len(errs) > 0 {
			handleNamespaceScopeParsingErrors(errs, config, currentNamespaceToMetrics)
		}

		workloads = scalable.FilterExcluded(
			workloads,
			config.IncludeLabels,
			config.ExcludeNamespaces,
			config.ExcludeWorkloads,
			currentNamespaceToMetrics,
			namespaceScopes,
			slog.Default(),
		)
		slog.Debug("scanning over workloads matching filters", "amount", len(workloads))

		policies := loadDownscalePolicies(client, config, namespaceScopes, ctx)

		var waitGroup sync.WaitGroup
		for _, workload := range workloads {
			waitGroup.Add(1)

			go func(workload scalable.Workload) {
				logger := workloadLogger(workload)

				logger.Debug("scanning workload")

				defer waitGroup.Done()

				workloadNamespaceMetrics, err := getWorkloadNamespaceMetrics(config, workload, currentNamespaceToMetrics)
				if err != nil && !errors.Is(err, ErrMetricsDisabled) {
					logger.Error("failed to get namespace metrics", "error", err)

					return
				}

				err = scanWorkload(
					workload, client, ctx, scopeDefault, scopeCli, scopeEnv, namespaceScopes, policies, workloadNamespaceMetrics, config, logger,
				)
				if err != nil {
					var scalingRefusedErr *scalable.ScalingRefusedError
					if errors.As(err, &scalingRefusedErr) {
						logger.Warn("scaling refused", "error", err)
					} else {
						logger.Error("failed to scan workload", "error", err)
					}

					return
				}

				logger.Debug("workload scan completed")
			}(workload)
		}

		waitGroup.Wait()
		slog.Debug("successfully scanned all workloads in target")

		policies.updateStatuses(client, ctx)

		downscalerMetrics.UpdateMetrics(
			config.MetricsEnabled,
			currentNamespaceToMetrics,
			previousNamespacesToMetrics,
			time.Since(start).Seconds(),
		)

		previousNamespacesToMetrics = currentNamespaceToMetrics

		if config.Once {
			slog.Debug("once is set to true, exiting")
			break
		}

		slog.Debug("waiting until next scan", "interval", config.Interval.String())
		time.Sleep(config.Interval)
	}

	return nil
}

func handleNamespaceScopeParsingErrors(
	errs []error,
	config *runtimeConfiguration,
	currentNamespaceToMetrics map[string]*metrics.NamespaceMetricsHolder,
) {
	for _, err := range errs {
		slog.Error("failed to get namespace annotations", "error", err)

		var namespaceScopeErr *kubernetes.NamespaceScopeError
		if !errors.As(err, &namespaceScopeErr) {
			continue
		}

		namespaceMetrics, metricsErr := getNamespaceMetrics(config, namespaceScopeErr.Namespace(), currentNamespaceToMetrics)
		if metricsErr != nil {
			if !errors.Is(metricsErr, ErrMetricsDisabled) {
				slog.Error("failed to get namespace metrics", "error", metricsErr, "namespace", namespaceScopeErr.Namespace())
			}

			continue
		}

		namespaceMetrics.MarkParsingNamespaceScopeError()
	}
}

// attemptScaling handles retries for scaling a workload in case of conflicts.
func attemptScaling(
	client kubernetes.Client,
	ctx context.Context,
	decision values.ScalingDecision,
	workload scalable.Workload,
	scopes values.Scopes,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	config *runtimeConfiguration,
	logger *slog.Logger,
) error {
	for retry := range config.MaxRetriesOnConflict + 1 {
		err := scaleWorkload(decision.Scaling, workload, scopes, workloadNamespaceMetrics, config, client, ctx, logger)
		if err != nil {
			if !strings.Contains(err.Error(), registry.OptimisticLockErrorMsg) {
				recordScalingError(err, workloadNamespaceMetrics)
				return err
			}

			logger.Warn("workload modified, retrying", "attempt", retry+1)

			err = client.RegetWorkload(workload, ctx)
			if err != nil {
				return fmt.Errorf("failed to fetch updated workload: %w", err)
			}

			continue
		}

		logger.Debug("successfully processed workload state")

		return nil
	}

	workloadNamespaceMetrics.IncrementConflictErrorsCount()
	logger.Error("failed to scale workload", "attempts", config.MaxRetriesOnConflict+1)

	return newMaxRetriesExceeded(config.MaxRetriesOnConflict)
}

func recordScalingError(err error, workloadNamespaceMetrics *metrics.NamespaceMetricsHolder) {
	var scalingInvalidErr *ScalingInvalidError
	if errors.As(err, &scalingInvalidErr) {
		workloadNamespaceMetrics.IncrementInvalidScalingValueErrorsCount()
		return
	}

	workloadNamespaceMetrics.IncrementGenericErrorsCount()
}

// getWorkloadScope parses the workload scope from the workload annotations.
// An empty scope is returned if the workload scope is disabled for the workload's namespace.
func getWorkloadScope(
	workload scalable.Workload,
	namespaceLabels map[string]string,
	eventLogger util.ResourceLogger,
	config *runtimeConfiguration,
	ctx context.Context,
	logger *slog.Logger,
) (*values.Scope, error) {
	scopeWorkload := values.NewScope()

	if config.DisableWorkloadScope.IsDisabled(workload.GetNamespace(), namespaceLabels) {
		logger.Debug(
			"workload scope is disabled for the namespace, ignoring workload annotations",
			"annotations", workload.GetAnnotations(),
		)

		return scopeWorkload, nil
	}

	logger.Debug(
		"parsing workload scope from annotations",
		"annotations", workload.GetAnnotations(),
	)

	if err := scopeWorkload.GetScopeFromAnnotations(workload.GetAnnotations(), eventLogger, logger, ctx); err != nil {
		return nil, fmt.Errorf("failed to parse workload scope from annotations: %w", err)
	}

	return scopeWorkload, nil
}

// scanWorkload runs a scan on the workload, determining the scaling and scaling the workload.
func scanWorkload(
	workload scalable.Workload,
	client kubernetes.Client,
	ctx context.Context,
	scopeDefault, scopeCli, scopeEnv *values.Scope,
	namespaceScopes map[string]*values.NamespaceScope,
	policies *downscalePolicies,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	config *runtimeConfiguration,
	logger *slog.Logger,
) error {
	eventLogger := kubernetes.NewEventLoggerForWorkload(client, workload)

	var err error

	namespaceScope, exists := namespaceScopes[workload.GetNamespace()]
	if !exists {
		return newNamespaceScopeRetrieveError(workload.GetNamespace())
	}

	scopeNamespace := namespaceScope.Scope

	scopeWorkload, err := getWorkloadScope(workload, namespaceScope.Labels, eventLogger, config, ctx, logger)
	if err != nil {
		workloadNamespaceMetrics.IncrementParsingWorkloadScopeErrorsCount()
		return err
	}

	scopePolicy, logger, err := policies.getPolicyScopeForWorkload(workload, logger)
	if err != nil {
		return err
	}

	scopes := values.Scopes{scopeWorkload, scopePolicy, scopeNamespace, scopeCli, scopeEnv, scopeDefault}

	logger.Debug("finished parsing all scopes", "scopes", scopes)

	gracePeriodEvaluation, err := scopes.IsInGracePeriod(
		config.TimeAnnotation,
		workload.GetAnnotations(),
		workload.GetCreationTimestamp().Time,
		eventLogger,
		logger,
		ctx,
	)
	if err != nil {
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()
		return fmt.Errorf("failed to get if workload is on grace period: %w", err)
	}

	if gracePeriodEvaluation.Matched {
		logger = logger.With(
			"scalingAction", "scalingGracePeriod",
			"decisionScope", gracePeriodEvaluation.Scope.String(),
		)
		logger.Debug("workload is on grace period, skipping")
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()

		return nil
	}

	exclusionEvaluation := scopes.GetExcludedWithScope(scopes)
	upscaleOnExclusion, upscaleScope := scopes.GetUpscaleExcluded()

	if exclusionEvaluation.Matched && !upscaleOnExclusion {
		logger = logger.With(
			"scalingAction", "scalingExcluded",
			"decisionScope", exclusionEvaluation.Scope.String(),
		)
		logger.Debug("workload is excluded, skipping")
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()

		return nil
	}

	decision := getCurrentScaling(exclusionEvaluation.Matched, upscaleOnExclusion, upscaleScope, &scopes, logger)
	logger = withScalingDecision(logger, decision)

	err = attemptScaling(client, ctx, decision, workload, scopes, workloadNamespaceMetrics, config, logger)
	if err != nil {
		return err
	}

	err = scaleChildrenIfNeeded(workload, client, ctx, decision, scopes, workloadNamespaceMetrics, config, logger)
	if err != nil {
		return err
	}

	return nil
}

// scaleChildrenIfNeeded scales workload's children when the scale-children scope setting is
// enabled, or unconditionally when workload itself requires it (see scalable.MustScaleChildren).
func scaleChildrenIfNeeded(
	workload scalable.Workload,
	client kubernetes.Client,
	ctx context.Context,
	decision values.ScalingDecision,
	scopes values.Scopes,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	config *runtimeConfiguration,
	logger *slog.Logger,
) error {
	if !scopes.GetScaleChildren() && !scalable.MustScaleChildren(workload) {
		return nil
	}

	childrenWorkloads, err := client.GetChildrenWorkloads(workload, ctx)
	if err != nil {
		return fmt.Errorf("failed to get children workloads: %w", err)
	}

	logger.Debug("scaling children workloads", "childrenCount", len(childrenWorkloads))
	scaleWorkloads(decision, childrenWorkloads, scopes, workloadNamespaceMetrics, client, ctx, config)

	return nil
}

func workloadResourceKind(workload scalable.Workload) string {
	kind := "workload"

	func() {
		defer func() { _ = recover() }()

		if resourceKind := workload.GroupVersionKind().Kind; resourceKind != "" {
			kind = resourceKind
		}
	}()

	return kind
}

func workloadLogger(workload scalable.Workload) *slog.Logger {
	return slog.Default().With(
		"workload", workload.GetName(),
		"namespace", workload.GetNamespace(),
		"kind", workloadResourceKind(workload),
	)
}

func withScalingDecision(logger *slog.Logger, decision values.ScalingDecision) *slog.Logger {
	valueKey := "decisionValue"
	if decision.Reason == values.DecisionReasonUpscaleOnExclusion {
		valueKey = "upscaleOnExclusion"
	}

	return logger.With(
		"scalingAction", decision.Scaling.String(),
		"decisionScope", decision.Scope.String(),
		valueKey, decision.Value.LogValue(),
	)
}

func getCurrentScaling(
	excluded, upscaleOnExclusion bool,
	upscaleScope values.ScopeID,
	scopes *values.Scopes,
	logger *slog.Logger,
) values.ScalingDecision {
	if upscaleOnExclusion && excluded {
		logger.Debug("upscaling excluded workload")

		return values.ScalingDecision{
			Scaling: values.ScalingUp,
			Scope:   upscaleScope,
			Value:   values.NewBooleanScalingValue(true),
			Reason:  values.DecisionReasonUpscaleOnExclusion,
		}
	}

	return scopes.GetCurrentScaling()
}

// scaleWorkloads scales the given workloads to the specified scaling concurrently and waits until all of them are processed.
func scaleWorkloads(
	decision values.ScalingDecision,
	workloads []scalable.Workload,
	scopes values.Scopes,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	client kubernetes.Client,
	ctx context.Context,
	config *runtimeConfiguration,
) {
	var waitGroup sync.WaitGroup
	for _, workload := range workloads {
		waitGroup.Add(1)

		go func(workload scalable.Workload) {
			defer waitGroup.Done()

			logger := withScalingDecision(workloadLogger(workload), decision)

			err := attemptScaling(client, ctx, decision, workload, scopes, workloadNamespaceMetrics, config, logger)
			if err != nil {
				var scalingRefusedErr *scalable.ScalingRefusedError
				if errors.As(err, &scalingRefusedErr) {
					logger.Warn("scaling refused", "error", err)
				} else {
					logger.Error("scaling operation failed", "error", err)
				}
			}
		}(workload)
	}

	waitGroup.Wait()
}

// scaleWorkload scales the given workload according to the given wanted scaling state.
func scaleWorkload(
	scaling values.Scaling,
	workload scalable.Workload,
	scopes values.Scopes,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	config *runtimeConfiguration,
	client kubernetes.Client,
	ctx context.Context,
	logger *slog.Logger,
) error {
	if skipped, err := handleNonScalingStates(scaling, workloadNamespaceMetrics, logger); skipped || err != nil {
		return err
	}

	switch scaling { //nolint:exhaustive // other states handled above
	case values.ScalingDown:
		return downscaleWorkload(scopes, workload, workloadNamespaceMetrics, config, client, ctx, logger)
	case values.ScalingUp:
		logger.Debug("upscaling workload")

		err := client.UpscaleWorkload(workload, config.ServerSidePatching, ctx, logger)
		if err != nil {
			return fmt.Errorf("failed to upscale workload: %w", err)
		}

		workloadNamespaceMetrics.IncrementUpscaledWorkloadsCount()
	}

	return nil
}

// handleNonScalingStates handles scaling states which do not result in scaling. Returns true if the workload should be skipped.
func handleNonScalingStates(
	scaling values.Scaling,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	logger *slog.Logger,
) (bool, error) {
	switch scaling { //nolint:exhaustive // only non-scaling states are handled
	case values.ScalingNone:
		logger.Debug("scaling is not set by any scope, skipping")
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()

		return true, nil
	case values.ScalingIgnore:
		logger.Debug("scaling is ignored, skipping")
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()

		return true, nil
	case values.ScalingIncomplete:
		logger.Warn("scaling times cannot be determined, skipping")
		workloadNamespaceMetrics.IncrementExcludedWorkloadsCount()

		return true, nil
	case values.ScalingMultiple:
		return true, newScalingInvalidError(
			`scaling values matched to multiple states.
this is the result of a faulty configuration where on a scope there is multiple values with the same priority
setting different scaling states at the same time (e.g. downtime-period and uptime-period or force-downtime and force-uptime)`,
		)
	}

	return false, nil
}

// downscaleWorkload downscales the given workload and updates the metrics.
func downscaleWorkload(
	scopes values.Scopes,
	workload scalable.Workload,
	workloadNamespaceMetrics *metrics.NamespaceMetricsHolder,
	config *runtimeConfiguration,
	client kubernetes.Client,
	ctx context.Context,
	logger *slog.Logger,
) error {
	logger.Debug("downscaling workload")

	downscaleReplicas, err := scopes.GetDownscaleReplicas()
	if err != nil {
		return fmt.Errorf("failed to get downscale replicas: %w", err)
	}

	savedResources, err := client.DownscaleWorkload(downscaleReplicas, workload, config.ServerSidePatching, ctx, logger)
	if errors.Is(err, kubernetes.ErrServerSidePatchPending) {
		logger.Debug("applying pending server-side patch from admission controller")

		if err = client.ApplyPendingServerSidePatch(workload, ctx); err != nil {
			return fmt.Errorf("failed to apply pending server-side patch: %w", err)
		}

		workloadNamespaceMetrics.IncrementDownscaledWorkloadsCount()

		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to downscale workload: %w", err)
	}

	workloadNamespaceMetrics.IncrementDownscaledWorkloadsCount()
	workloadNamespaceMetrics.IncrementSavedResources(savedResources)

	return nil
}

func initMetrics(config *runtimeConfiguration) *metrics.Metrics {
	if !config.MetricsEnabled {
		return nil
	}

	go serveMetrics()

	m := metrics.NewMetrics(config.DryRun)
	m.RegisterAll()
	slog.Info("metrics initialized")

	return m
}

// getWorkloadNamespaceMetrics retrieves the metrics holder for the workload's namespace.
func getWorkloadNamespaceMetrics(
	config *runtimeConfiguration,
	workload scalable.Workload,
	currentNamespaceToMetrics map[string]*metrics.NamespaceMetricsHolder,
) (*metrics.NamespaceMetricsHolder, error) {
	if !config.MetricsEnabled {
		return nil, ErrMetricsDisabled
	}

	workloadNamespaceMetrics, ok := currentNamespaceToMetrics[workload.GetNamespace()]
	if !ok {
		return nil, NewMetricHolderNotFoundError(workload.GetNamespace())
	}

	return workloadNamespaceMetrics, nil
}

func getNamespaceMetrics(
	config *runtimeConfiguration,
	namespace string,
	currentNamespaceToMetrics map[string]*metrics.NamespaceMetricsHolder,
) (*metrics.NamespaceMetricsHolder, error) {
	if !config.MetricsEnabled {
		return nil, ErrMetricsDisabled
	}

	namespaceMetrics, ok := currentNamespaceToMetrics[namespace]
	if !ok {
		return nil, NewMetricHolderNotFoundError(namespace)
	}

	return namespaceMetrics, nil
}

// newNamespaceToMetrics creates a new map for namespace to metrics holder if metrics are enabled.
func newNamespaceToMetrics(config *runtimeConfiguration) map[string]*metrics.NamespaceMetricsHolder {
	if config.MetricsEnabled {
		return make(map[string]*metrics.NamespaceMetricsHolder)
	}

	return nil
}
