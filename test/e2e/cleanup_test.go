//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// removeTimeout bounds each wait while services and their storage go.
const removeTimeout = 10 * time.Minute

// cleanUpAfterRun removes what only this run needs: the downscaler, so it
// stops scaling, then the services and their storage, which hold several GB of
// memory. cert-manager and the operators stay for the next run and for other
// tools on the cluster.
func cleanUpAfterRun() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*removeTimeout)
	defer cancel()

	// Setup can stop before it replaces the services of another profile.
	if left, ok := profiles[namespaceProfile(ctx)]; ok {
		active = left
	}

	var errs []error

	if err := removeDownscaler(ctx); err != nil {
		progress("could not remove the downscaler: %v", err)
		errs = append(errs, err)
	}

	for _, name := range ownNamespaces {
		if err := removeOwnNamespace(ctx, name); err != nil {
			progress("could not remove what the %s tests left: %v", name, err)
			errs = append(errs, err)
		}
	}

	if err := removeSecondNamespace(ctx); err != nil {
		progress("could not remove the %s namespace: %v", secondNamespace, err)
		errs = append(errs, err)
	}

	if err := removeServices(ctx, active.namespaceFile); err != nil {
		progress("could not remove the services: %v", err)
		errs = append(errs, fmt.Errorf("remove the services: %w", err))
	}

	return errors.Join(errs...)
}

// removeDownscaler uninstalls the suite's downscaler release, and removes its
// namespace when the suite created it. A release or namespace someone else
// installed stays, also when setup stopped before installing anything.
func removeDownscaler(ctx context.Context) error {
	owner, err := downscalerRelease()
	if err != nil {
		return err
	}

	if owner == suiteRelease {
		progress("removing the downscaler, so it stops scaling services after the run")

		if err := helm("uninstall", release, "-n", downscalerNamespace, "--wait", "--timeout=2m"); err != nil {
			return fmt.Errorf("uninstall %s: %w", release, err)
		}
	}

	ours, err := createdBySuite(ctx, downscalerNamespace)
	if err != nil || !ours {
		return err
	}

	// Someone may have installed something of their own there since.
	others, err := k8s.kube.AppsV1().Deployments(downscalerNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the Deployments in %s: %w", downscalerNamespace, err)
	}

	if len(others.Items) > 0 {
		progress("keeping the %s namespace, as Deployment %s in it isn't the suite's", downscalerNamespace, others.Items[0].Name)
		return nil
	}

	err = k8s.kube.CoreV1().Namespaces().Delete(ctx, downscalerNamespace, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove the %s namespace: %w", downscalerNamespace, err)
	}

	return waitForNamespaceGone(ctx, downscalerNamespace)
}

// removeServices deletes the services in a profile's file, then their storage,
// and waits until both are gone. The test namespace stays: it is empty
// afterwards, and keeping it avoids racing the next run's setup.
func removeServices(ctx context.Context, profileFile string) error {
	progress("removing the services and their storage in %s", testNamespace)

	for _, file := range []string{lateServices, profileFile} {
		if err := deleteObjects(ctx, file); err != nil {
			return err
		}
	}

	// Storage can only go once no pod uses it.
	if err := waitUntilNone(ctx, "pods", func(ctx context.Context) (int, error) {
		pods, err := k8s.kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return 0, err
		}

		return len(pods.Items), nil
	}); err != nil {
		return err
	}

	err := k8s.client.DeleteAllOf(ctx, &corev1.PersistentVolumeClaim{}, ctrlclient.InNamespace(testNamespace))
	if err != nil {
		return fmt.Errorf("delete the storage in %s: %w", testNamespace, err)
	}

	if err := waitUntilNone(ctx, "storage claims", func(ctx context.Context) (int, error) {
		claims, err := k8s.kube.CoreV1().PersistentVolumeClaims(testNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return 0, err
		}

		return len(claims.Items), nil
	}); err != nil {
		return err
	}

	progress("services and storage in %s removed", testNamespace)

	return nil
}

// readObjects is every object in a file in testdata.
func readObjects(file string) ([]*unstructured.Unstructured, error) {
	manifests, err := os.ReadFile(testdata(file))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}

	objects, err := decodeManifests(manifests)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return objects, nil
}

// deleteObjects deletes every object in a file with services, and
// waits until they are gone. Setup can stop before a service has any pods, so
// looking for pods alone would miss it.
func deleteObjects(ctx context.Context, file string) error {
	objects, err := readObjects(file)
	if err != nil {
		return err
	}

	for _, object := range objects {
		if object.GetNamespace() == "" {
			object.SetNamespace(testNamespace)
		}

		err := k8s.client.Delete(ctx, object, ctrlclient.PropagationPolicy(metav1.DeletePropagationForeground))
		if err != nil && !isGone(err) {
			return fmt.Errorf("delete %s %s: %w", object.GetKind(), object.GetName(), err)
		}
	}

	return waitUntilNone(ctx, "services", func(ctx context.Context) (int, error) {
		left := 0

		for _, object := range objects {
			err := k8s.client.Get(ctx, ctrlclient.ObjectKeyFromObject(object), object.DeepCopy())
			if err != nil && !isGone(err) {
				return 0, err
			}

			if err == nil {
				left++
			}
		}

		return left, nil
	})
}

// isGone says whether an object isn't there, also when its operator was never
// installed and the cluster doesn't know its kind.
func isGone(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// waitUntilNone waits until count reports nothing left in the test namespace.
func waitUntilNone(ctx context.Context, what string, count func(context.Context) (int, error)) error {
	left := 0

	err := wait.PollUntilContextTimeout(ctx, pollInterval, removeTimeout, true, func(ctx context.Context) (bool, error) {
		var err error

		left, err = count(ctx)
		if err != nil {
			return false, err
		}

		return left == 0, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			return fmt.Errorf("%d %s still in %s after %s: %w", left, what, testNamespace, removeTimeout, errNotReady)
		}

		return fmt.Errorf("list %s in %s: %w", what, testNamespace, err)
	}

	return nil
}
