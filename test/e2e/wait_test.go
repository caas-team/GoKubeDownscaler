//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	setupWaitTimeout = 5 * time.Minute
	pollInterval     = 2 * time.Second
)

var errNotReady = errors.New("not ready in time")

// workload names a Deployment or StatefulSet to wait for.
type workload struct {
	namespace, kind, name string
}

func deployment(namespace, name string) workload  { return workload{namespace, "deployment", name} }
func statefulSet(namespace, name string) workload { return workload{namespace, "statefulset", name} }

// waitForReady waits, one after the other, until every workload has rolled out
// its latest version and all its copies are ready, like kubectl rollout status.
func waitForReady(ctx context.Context, workloads ...workload) error {
	for _, target := range workloads {
		if err := waitForWorkload(ctx, target); err != nil {
			return err
		}
	}

	return nil
}

func waitForWorkload(ctx context.Context, target workload) error {
	state := "not found"

	err := wait.PollUntilContextTimeout(ctx, pollInterval, setupWaitTimeout, true, func(ctx context.Context) (bool, error) {
		now, err := workloadState(ctx, target)
		if apierrors.IsNotFound(err) {
			state = "not found"
			return false, nil
		}

		if err != nil {
			return false, err
		}

		state = now.state

		return now.done, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			return fmt.Errorf("%s %s/%s after %s (%s): %w", target.kind, target.namespace, target.name, setupWaitTimeout, state, errNotReady)
		}

		return fmt.Errorf("%s %s/%s: %w", target.kind, target.namespace, target.name, err)
	}

	return nil
}

// rollout says whether a workload has rolled out its latest version with all
// copies ready, and describes where it is.
type rollout struct {
	done  bool
	state string
}

// workloadState reads where the workload's rollout is.
func workloadState(ctx context.Context, target workload) (rollout, error) {
	switch target.kind {
	case "deployment":
		return deploymentState(ctx, target)
	case "statefulset":
		return statefulSetState(ctx, target)
	default:
		return rollout{}, fmt.Errorf("unknown workload kind %q", target.kind) //nolint:err113 // a programming mistake
	}
}

func deploymentState(ctx context.Context, target workload) (rollout, error) {
	deploy, err := k8s.kube.AppsV1().Deployments(target.namespace).Get(ctx, target.name, metav1.GetOptions{})
	if err != nil {
		return rollout{}, err
	}

	want := wantedReplicas(deploy.Spec.Replicas)
	status := deploy.Status

	return rollout{
		done: status.ObservedGeneration >= deploy.Generation &&
			status.UpdatedReplicas == want && status.Replicas == want && status.AvailableReplicas == want,
		state: fmt.Sprintf("%d of %d updated, %d available, %d in total",
			status.UpdatedReplicas, want, status.AvailableReplicas, status.Replicas),
	}, nil
}

func statefulSetState(ctx context.Context, target workload) (rollout, error) {
	set, err := k8s.kube.AppsV1().StatefulSets(target.namespace).Get(ctx, target.name, metav1.GetOptions{})
	if err != nil {
		return rollout{}, err
	}

	want := wantedReplicas(set.Spec.Replicas)
	status := set.Status

	return rollout{
		done: status.ObservedGeneration >= set.Generation &&
			status.UpdatedReplicas == want && status.ReadyReplicas == want && status.CurrentRevision == status.UpdateRevision,
		state: fmt.Sprintf("%d of %d updated, %d ready", status.UpdatedReplicas, want, status.ReadyReplicas),
	}, nil
}

// wantedReplicas is the number of copies asked for; Kubernetes treats unset as 1.
func wantedReplicas(replicas *int32) int32 {
	if replicas == nil {
		return 1
	}

	return *replicas
}

// waitForNamespaceGone waits until a namespace that is being deleted has gone.
// If it is stuck, the error says what Kubernetes reports is holding it.
func waitForNamespaceGone(ctx context.Context, name string) error {
	var blocking []string

	err := wait.PollUntilContextTimeout(ctx, pollInterval, setupWaitTimeout, true, func(ctx context.Context) (bool, error) {
		namespace, err := k8s.kube.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		if err != nil {
			return false, err
		}

		blocking = blocking[:0]

		for _, c := range namespace.Status.Conditions {
			if c.Status == corev1.ConditionTrue {
				blocking = append(blocking, c.Message)
			}
		}

		return false, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			return fmt.Errorf("namespace %s is stuck deleting after %s (%s): %w",
				name, setupWaitTimeout, strings.Join(blocking, "; "), errNotReady)
		}

		return fmt.Errorf("namespace %s: %w", name, err)
	}

	return nil
}
