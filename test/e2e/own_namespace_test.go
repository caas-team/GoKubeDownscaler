//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Tests that need their own installation of the downscaler get their own
// namespace too, so they can run at the same time as the others.

// ownNamespaces is the name of each group of tests with a namespace of its own.
var ownNamespaces = []string{"upgrade", "schedule", "partly", "webhook"}

// ownNamespaceLabel selects or skips these tests with --label-filter.
const ownNamespaceLabel = "own-namespace"

// inOwnNamespace describes tests that run in their own namespace, with only the
// services they need. How many pods those have makes no difference to what these
// tests check, so they only run in the single setup.
//
//nolint:unparam // like Describe, it returns something so it can be called outside a function
func inOwnNamespace(text, name string, needs []func() service, tests func()) bool {
	if active.copies > 1 {
		return true
	}

	return Describe(text+" "+active.title, Label(ownNamespaceLabel), Ordered, ContinueOnFailure, func() {
		BeforeAll(func(ctx SpecContext) {
			needsOwnInstallation()

			// Whatever a run that was killed left behind.
			Expect(removeOwnNamespace(ctx, name)).To(Succeed())

			goBack := moveTo(name, needs)

			DeferCleanup(func(ctx SpecContext) {
				goBack()
				Expect(removeOwnNamespace(ctx, name)).To(Succeed())
			}, NodeTimeout(2*removeTimeout))

			Expect(createServices(ctx)).To(Succeed())

			if len(needs) == 0 {
				return
			}

			DeferCleanup(showPodChanges(allTargets()...))
			waitFor(ctx, readyTimeout, everythingHealthy()...)
			writeTestData(ctx)
			recordReplicas(ctx)
		})

		tests()
	})
}

// moveTo makes every check and helper use another namespace and downscaler, until
// the function it returns is called. Ginkgo runs tests at the same time in
// separate processes, so this doesn't affect the others.
func moveTo(name string, needs []func() service) func() {
	namespace, downscaler, helmRelease, deploy := testNamespace, downscalerNamespace, release, deploymentName
	state, running := shared, runningServices

	testNamespace = mainNamespace + "-" + name
	downscalerNamespace = "downscaler-for-e2e-" + name
	release = "gkd-" + name
	deploymentName = release + "-go-kube-downscaler"
	shared.Replicas, shared.Restarts = map[string]int64{}, map[string]int32{}
	runningServices = needs

	return func() {
		testNamespace, downscalerNamespace, release, deploymentName = namespace, downscaler, helmRelease, deploy
		shared, runningServices = state, running
	}
}

// createServices creates the test namespace and the services the tests need,
// with the plain Deployments. It never takes over a namespace someone else made.
func createServices(ctx context.Context) error {
	existed, err := namespaceExists(ctx, testNamespace)
	if err != nil {
		return err
	}

	if existed {
		return fmt.Errorf("namespace %s %w", testNamespace, errNotSuites)
	}

	if err := applyManifests(ctx, fmt.Appendf(nil, "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    %s: e2e\n",
		testNamespace, createdByLabel), ""); err != nil {
		return err
	}

	if len(services()) == 0 {
		return nil
	}

	if err := applyFile(ctx, testdata("mongodb-access.yaml"), testNamespace); err != nil {
		return err
	}

	objects, err := readObjects(active.namespaceFile)
	if err != nil {
		return err
	}

	for _, object := range objects {
		if !needed(object) {
			continue
		}

		if err := applyObject(ctx, object, testNamespace); err != nil {
			return err
		}
	}

	return nil
}

// needed says whether an object belongs to one of the services the tests need,
// or to all of them.
func needed(object *unstructured.Unstructured) bool {
	kind := object.GetKind()

	return kind == "Deployment" || kind == "Secret" ||
		slices.ContainsFunc(allTargets(), func(t target) bool { return t.gvk.Kind == kind })
}

// removeOwnNamespace removes the downscaler, the services and the namespaces of
// one group of tests, as far as the suite made them.
func removeOwnNamespace(ctx context.Context, name string) error {
	defer moveTo(name, nil)()

	if err := removeDownscaler(ctx); err != nil {
		return err
	}

	ours, err := createdBySuite(ctx, testNamespace)
	if err != nil || !ours {
		return err
	}

	// The operators have to remove their services before the namespace can go.
	if err := removeServices(ctx, profiles["single"].namespaceFile); err != nil {
		return err
	}

	err = k8s.kube.CoreV1().Namespaces().Delete(ctx, testNamespace, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove the %s namespace: %w", testNamespace, err)
	}

	return waitForNamespaceGone(ctx, testNamespace)
}
