//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// setupStep is one part of the setup. Every step can be repeated.
type setupStep struct {
	name     string
	operator bool // part of an operators-only setup
	run      func() error
}

// setupSteps installs cert-manager, the five operators, the sample workloads and
// the downscaler built from this checkout. With E2E_SKIP_SETUP=1 it only checks
// what is there and applies the sample workloads.
func setupSteps(ctx context.Context) []setupStep {
	if os.Getenv("E2E_SKIP_SETUP") == "1" {
		return []setupStep{
			{"nodes", false, func() error { return checkNodes(ctx) }},
			{"existing setup", false, func() error { return checkSkippedSetup(ctx) }},
			{"sample workloads", false, func() error { return applyServices(ctx) }},
			{"downscaler access", false, func() error { return checkDownscalerAccess(ctx) }},
		}
	}

	return []setupStep{
		{"nodes", false, func() error { return checkNodes(ctx) }},
		{"helm repositories", true, helmRepos},
		{"cert-manager", false, func() error {
			if err := helmInstall("cert-manager", "jetstack/cert-manager", certManagerVersion, "cert-manager",
				"crds.enabled=true"); err != nil {
				return err
			}

			return waitForReady(ctx,
				deployment("cert-manager", "cert-manager"),
				deployment("cert-manager", "cert-manager-cainjector"),
				deployment("cert-manager", "cert-manager-webhook"),
			)
		}},
		{"data namespace", true, func() error { return prepareNamespace(ctx) }},
		{"RabbitMQ operator", true, func() error { return installRabbitMQOperator(ctx) }},
		{"ECK operator", true, func() error {
			return helmInstall("elastic-operator", "elastic/eck-operator", eckVersion, "elastic-system")
		}},
		{"Redis operator", true, func() error {
			return helmInstall("redis-operator", "ot-helm/redis-operator", redisVersion, "redis-operator")
		}},
		{"CloudNativePG operator", true, func() error {
			return helmInstall("cnpg", "cnpg/cloudnative-pg", cnpgVersion, "cnpg-system")
		}},
		{"MongoDB Community operator", true, func() error {
			return helmInstall("community-operator", "mongodb/community-operator", mongodbVersion, "mongodb-operator",
				// Every namespace, so other tools sharing the cluster can run MongoDB
				// in their own namespaces. They bring their own database service account.
				"operator.watchNamespace=*", "database.namespace="+testNamespace)
		}},
		{"operators ready", true, func() error {
			return waitForReady(ctx, operators()...)
		}},
		{"sample workloads", false, func() error { return applyServices(ctx) }},
		{"downscaler", false, func() error { return deployDownscaler(ctx) }},
		{"downscaler access", false, func() error { return checkDownscalerAccess(ctx) }},
	}
}

func operators() []workload {
	return []workload{
		deployment("rabbitmq-system", "rabbitmq-cluster-operator"),
		statefulSet("elastic-system", "elastic-operator"),
		deployment("redis-operator", "redis-operator"),
		deployment("cnpg-system", "cnpg-cloudnative-pg"),
		deployment("mongodb-operator", "mongodb-kubernetes-operator"),
	}
}

// setUpOperators installs only the operators and checks they are ready.
func setUpOperators(ctx context.Context) error {
	for _, s := range setupSteps(ctx) {
		if !s.operator {
			continue
		}

		start := time.Now()

		if err := s.run(); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}

		progress("setup: %s done in %s", s.name, since(start))
	}

	return nil
}

func testdata(file string) string {
	return filepath.Join(repoRoot, "test", "e2e", "testdata", file)
}

// applyServices waits for an earlier cleanup to finish and clears what earlier
// runs left behind. It then applies the profile's services file, which puts
// every setting in it back, and checks that every service exists.
func applyServices(ctx context.Context) error {
	if err := waitForDeletions(ctx); err != nil {
		return err
	}

	if err := clearLeftovers(ctx); err != nil {
		return err
	}

	path := testdata(active.namespaceFile)

	if err := applyFile(ctx, path, testNamespace); err != nil {
		return err
	}

	return checkServicesExist(ctx, path)
}
