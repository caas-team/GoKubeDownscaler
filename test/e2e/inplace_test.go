//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Before any test, the run puts back everything it needs, whatever an earlier
// run, a run that stopped halfway or a change by hand left behind.

// serviceKinds is every kind of service the tests use, and the workloads their
// operators create for them.
var serviceKinds = []schema.GroupVersionKind{
	rabbitmqClusterGVK, elasticsearchGVK, redisGVK, redisReplicationGVK, redisSentinelGVK, cnpgClusterGVK, mongoDBCommunityGVK,
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	statefulSetGVK,
}

var errServiceMissing = errors.New("services are missing right after they were applied")

// waitForDeletions waits until nothing in the test namespace is being deleted
// any more. Kubernetes accepts changes to an object that is being deleted and
// then still removes it, so a service applied too early would vanish again.
func waitForDeletions(ctx context.Context) error {
	var deleting []string

	last := ""

	err := wait.PollUntilContextTimeout(ctx, pollInterval, setupWaitTimeout, true, func(ctx context.Context) (bool, error) {
		var err error

		deleting, err = beingDeleted(ctx)
		if err != nil {
			return false, err
		}

		if now := strings.Join(deleting, ", "); now != last && now != "" {
			progress("waiting for an earlier deletion in %s to finish: %s", testNamespace, now)

			last = now
		}

		return len(deleting) == 0, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			return fmt.Errorf("still being deleted in %s after %s: %s: %w",
				testNamespace, setupWaitTimeout, strings.Join(deleting, ", "), errNotReady)
		}

		return fmt.Errorf("wait for earlier deletions in %s: %w", testNamespace, err)
	}

	if last != "" {
		progress("the earlier deletion in %s has finished", testNamespace)
	}

	return nil
}

// beingDeleted names every service, pod and storage claim in the test
// namespace that is being deleted.
func beingDeleted(ctx context.Context) ([]string, error) {
	kinds := append(slices.Clone(serviceKinds),
		corev1.SchemeGroupVersion.WithKind("Pod"),
		corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"),
	)

	var deleting []string

	for _, gvk := range kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))

		if err := k8s.client.List(ctx, list, ctrlclient.InNamespace(testNamespace)); err != nil {
			return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
		}

		for i := range list.Items {
			if list.Items[i].GetDeletionTimestamp() != nil {
				deleting = append(deleting, gvk.Kind+" "+list.Items[i].GetName())
			}
		}
	}

	return deleting, nil
}

// checkServicesExist fails when a service from the profile's file is missing
// or being deleted, so the run stops here and names it.
func checkServicesExist(ctx context.Context, path string) error {
	manifests, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	objects, err := decodeManifests(manifests)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	var missing []string

	for _, object := range objects {
		key := ctrlclient.ObjectKeyFromObject(object)

		namespaced, err := k8s.client.IsObjectNamespaced(object)
		if err != nil {
			return fmt.Errorf("%s %s: %w", object.GetKind(), object.GetName(), err)
		}

		if namespaced && key.Namespace == "" {
			key.Namespace = testNamespace
		}

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(object.GroupVersionKind())

		err = k8s.client.Get(ctx, key, live)

		switch {
		case apierrors.IsNotFound(err):
			missing = append(missing, object.GetKind()+" "+object.GetName()+" (not found)")
		case err != nil:
			return fmt.Errorf("read %s %s: %w", object.GetKind(), object.GetName(), err)
		case live.GetDeletionTimestamp() != nil:
			missing = append(missing, object.GetKind()+" "+object.GetName()+" (being deleted)")
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", errServiceMissing, strings.Join(missing, ", "))
	}

	progress("all %d objects in %s exist", len(objects), filepath.Base(path))

	return nil
}

// clearLeftovers puts back what an earlier scale down left in the test namespace.
// Applying the services file afterwards puts every other setting back.
func clearLeftovers(ctx context.Context) error {
	if err := clearNamespace(ctx); err != nil {
		return err
	}

	for _, gvk := range serviceKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))

		if err := k8s.client.List(ctx, list, ctrlclient.InNamespace(testNamespace)); err != nil {
			return fmt.Errorf("list %s: %w", gvk.Kind, err)
		}

		for i := range list.Items {
			if err := putBack(ctx, &list.Items[i]); err != nil {
				return err
			}
		}
	}

	return nil
}

// clearNamespace removes the downscaler's annotations from the test namespace.
func clearNamespace(ctx context.Context) error {
	namespace, err := k8s.kube.CoreV1().Namespaces().Get(ctx, testNamespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read namespace %s: %w", testNamespace, err)
	}

	patch := leftoverAnnotations(namespace.Annotations)
	if len(patch) == 0 {
		return nil
	}

	progress("put back: namespace %s: %s", testNamespace, describeAnnotations(patch))

	return patchNamespaceAnnotations(ctx, patch)
}

// putBack undoes a scale down of one object.
func putBack(ctx context.Context, obj *unstructured.Unstructured) error {
	annotations := obj.GetAnnotations()

	patch := leftoverAnnotations(annotations)
	if len(patch) == 0 {
		return nil
	}

	// Deployments and StatefulSets get back the replicas the downscaler saved.
	// ECK, for one, would not restore those of its StatefulSets.
	if replicas, err := strconv.ParseInt(annotations[originalReplicas], 10, 32); err == nil && obj.GroupVersionKind().Group == "apps" {
		progress("put back: %s %s: set replicas=%d", obj.GetKind(), obj.GetName(), replicas)

		if err := patchCR(ctx, obj.GroupVersionKind(), obj.GetName(), map[string]any{"spec": map[string]any{"replicas": replicas}}); err != nil {
			return fmt.Errorf("put back the replicas of %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}

	progress("put back: %s %s: %s", obj.GetKind(), obj.GetName(), describeAnnotations(patch))

	if err := patchCRAnnotations(ctx, obj.GroupVersionKind(), obj.GetName(), patch); err != nil {
		return fmt.Errorf("put back %s %s: %w", obj.GetKind(), obj.GetName(), err)
	}

	return nil
}

// leftoverAnnotations is a patch that removes every downscaler/ annotation, and
// hands a service that is scaled down back to its operator.
func leftoverAnnotations(annotations map[string]string) map[string]any {
	patch := map[string]any{}

	for key, value := range annotations {
		switch {
		case strings.HasPrefix(key, "downscaler/"):
			patch[key] = nil
		case key == eckPause && value == "true":
			patch[key] = "false"
		case key == cnpgHibernation && value == "on":
			patch[key] = "off"
		case value == "true" && (key == redisSkip || key == redisReplicationSkip || key == redisSentinelSkip):
			patch[key] = nil
		}
	}

	return patch
}

// downscalerResources is every resource the downscaler scales in the tests,
// as group and plural name.
var downscalerResources = []struct{ group, resource string }{
	{"apps", "deployments"},
	{"apps", "statefulsets"},
	{"rabbitmq.com", "rabbitmqclusters"},
	{"elasticsearch.k8s.elastic.co", "elasticsearches"},
	{"redis.redis.opstreelabs.in", "redis"},
	{"redis.redis.opstreelabs.in", "redisreplications"},
	{"redis.redis.opstreelabs.in", "redissentinels"},
	{"postgresql.cnpg.io", "clusters"},
	{"mongodbcommunity.mongodb.com", "mongodbcommunity"},
}

var errNoAccess = errors.New("the downscaler is missing permissions it needs")

// checkDownscalerAccess asks Kubernetes whether the downscaler's service
// account may list and update every resource it scales in the test namespace.
func checkDownscalerAccess(ctx context.Context) error {
	user := "system:serviceaccount:" + downscalerNamespace + ":" + deploymentName

	var missing []string

	for _, r := range downscalerResources {
		for _, verb := range []string{"list", "update"} {
			review, err := k8s.kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User: user,
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: testNamespace, Verb: verb, Group: r.group, Resource: r.resource,
					},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("ask whether the downscaler may %s %s: %w", verb, r.resource, err)
			}

			if !review.Status.Allowed {
				missing = append(missing, verb+" "+r.resource)
			}
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("%w in namespace %s: %s (reinstall the chart: run without E2E_SKIP_SETUP)",
			errNoAccess, testNamespace, strings.Join(missing, ", "))
	}

	progress("the downscaler may list and update every resource it scales in %s", testNamespace)

	return nil
}
