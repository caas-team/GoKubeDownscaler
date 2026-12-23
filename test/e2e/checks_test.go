//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	originalReplicas  = "downscaler/original-replicas"
	forceDowntime     = "downscaler/force-downtime"
	forceUptime       = "downscaler/force-uptime"
	downscaleReplicas = "downscaler/downscale-replicas"
	exclude           = "downscaler/exclude"
	downtime          = "downscaler/downtime"
	eckPause          = "eck.k8s.elastic.co/pause-orchestration"
	cnpgHibernation   = "cnpg.io/hibernation"
	// The Redis operator checks these keys in lowercase, whatever its docs say.
	redisSkip            = "redis.opstreelabs.in/skip-reconcile"
	redisReplicationSkip = "redisreplication.opstreelabs.in/skip-reconcile"
	redisSentinelSkip    = "redissentinel.opstreelabs.in/skip-reconcile"

	healthPort  = "8081"
	metricsPort = "8085"

	readyTimeout = 15 * time.Minute
	scaleTimeout = 5 * time.Minute

	// checkInterval is how often a wait looks again.
	checkInterval = time.Second
)

var statefulSetGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}

// Custom resource kinds the tests read.
var (
	rabbitmqClusterGVK  = schema.GroupVersionKind{Group: "rabbitmq.com", Version: "v1beta1", Kind: "RabbitmqCluster"}
	elasticsearchGVK    = schema.GroupVersionKind{Group: "elasticsearch.k8s.elastic.co", Version: "v1", Kind: "Elasticsearch"}
	redisGVK            = schema.GroupVersionKind{Group: "redis.redis.opstreelabs.in", Version: "v1beta2", Kind: "Redis"}
	redisReplicationGVK = schema.GroupVersionKind{Group: "redis.redis.opstreelabs.in", Version: "v1beta2", Kind: "RedisReplication"}
	redisSentinelGVK    = schema.GroupVersionKind{Group: "redis.redis.opstreelabs.in", Version: "v1beta2", Kind: "RedisSentinel"}
	cnpgClusterGVK      = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	mongoDBCommunityGVK = schema.GroupVersionKind{Group: "mongodbcommunity.mongodb.com", Version: "v1", Kind: "MongoDBCommunity"}
)

// check reports whether one expected state holds, and what it saw if not.
type check struct {
	name string
	ok   func(ctx context.Context) (bool, string)
}

// describeAnnotations reads an annotation patch as "set k=v, remove k".
func describeAnnotations(annotations map[string]any) string {
	keys := make([]string, 0, len(annotations))
	for key := range annotations {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	parts := make([]string, 0, len(keys))

	for _, key := range keys {
		if annotations[key] == nil {
			parts = append(parts, "remove "+key)
		} else {
			parts = append(parts, fmt.Sprintf("set %s=%v", key, annotations[key]))
		}
	}

	return strings.Join(parts, ", ")
}

func getCR(ctx context.Context, gvk schema.GroupVersionKind, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)

	err := k8s.client.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, obj)

	return obj, err
}

func crString(ctx context.Context, gvk schema.GroupVersionKind, name string, path ...string) string {
	obj, err := getCR(ctx, gvk, name)
	if err != nil {
		return "error: " + err.Error()
	}

	value, _, _ := unstructured.NestedFieldNoCopy(obj.Object, path...)

	return fmt.Sprint(value)
}

func crInt(gvk schema.GroupVersionKind, name string, want int64, path ...string) check {
	return check{
		name: fmt.Sprintf("%s %s %s is %d", gvk.Kind, name, strings.Join(path, "."), want),
		ok: func(ctx context.Context) (bool, string) {
			seen := crString(ctx, gvk, name, path...)
			return seen == strconv.FormatInt(want, 10), seen
		},
	}
}

// crAnnotation expects an annotation value; "" means the annotation is absent.
func crAnnotation(gvk schema.GroupVersionKind, name, key, want string) check {
	return check{
		name: fmt.Sprintf("%s %s annotation %s is %q", gvk.Kind, name, key, want),
		ok: func(ctx context.Context) (bool, string) {
			obj, err := getCR(ctx, gvk, name)
			if err != nil {
				return false, err.Error()
			}

			seen := obj.GetAnnotations()[key]

			return seen == want, fmt.Sprintf("%q", seen)
		},
	}
}

func getSts(ctx context.Context, name string) (*appsv1.StatefulSet, error) {
	return k8s.kube.AppsV1().StatefulSets(testNamespace).Get(ctx, name, metav1.GetOptions{})
}

func stsAt(name string, want int64) check {
	return check{
		name: fmt.Sprintf("StatefulSet %s has %d replicas", name, want),
		ok: func(ctx context.Context) (bool, string) {
			sts, err := getSts(ctx, name)
			if err != nil {
				return false, err.Error()
			}

			return int64(*sts.Spec.Replicas) == want, strconv.Itoa(int(*sts.Spec.Replicas))
		},
	}
}

// stsRevisions is the revision of each StatefulSet's pods, which changes when
// anything about the pods does.
func stsRevisions(ctx context.Context, names []string) map[string]string {
	revisions := make(map[string]string, len(names))

	for _, name := range names {
		sts, err := getSts(ctx, name)
		Expect(err).NotTo(HaveOccurred())

		revisions[name] = sts.Status.UpdateRevision
	}

	return revisions
}

func stsRevisionIs(name, want string) check {
	return check{
		name: fmt.Sprintf("StatefulSet %s has the same pods as before, revision %s", name, want),
		ok: func(ctx context.Context) (bool, string) {
			sts, err := getSts(ctx, name)
			if err != nil {
				return false, err.Error()
			}

			return sts.Status.UpdateRevision == want, sts.Status.UpdateRevision
		},
	}
}

func stsAnnotationIs(name, key, want string) check {
	return check{
		name: fmt.Sprintf("StatefulSet %s annotation %s is %q", name, key, want),
		ok: func(ctx context.Context) (bool, string) {
			sts, err := getSts(ctx, name)
			if err != nil {
				return false, err.Error()
			}

			return sts.Annotations[key] == want, fmt.Sprintf("%q", sts.Annotations[key])
		},
	}
}

func getDeployment(ctx context.Context, name string) *appsv1.Deployment {
	deploy, err := k8s.kube.AppsV1().Deployments(testNamespace).Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	return deploy
}

func deploymentAt(name string, want int64) check {
	return check{
		name: fmt.Sprintf("Deployment %s has %d replicas", name, want),
		ok: func(ctx context.Context) (bool, string) {
			deploy, err := k8s.kube.AppsV1().Deployments(testNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}

			return int64(*deploy.Spec.Replicas) == want, strconv.Itoa(int(*deploy.Spec.Replicas))
		},
	}
}

// podsReady holds when every pod in the test namespace is ready or has completed.
func podsReady(ctx context.Context) (bool, string) {
	pods, err := k8s.kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err.Error()
	}

	if len(pods.Items) == 0 {
		return false, "no pods yet"
	}

	var waiting []string

	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || (isReady(&pod) && pod.DeletionTimestamp == nil) {
			continue
		}

		waiting = append(waiting, pod.Name+" ("+string(pod.Status.Phase)+")")
	}

	return len(waiting) == 0, "not ready: " + strings.Join(waiting, ", ")
}

func isReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

func downscalerReady(ctx context.Context) (bool, string) {
	deploy, err := k8s.kube.AppsV1().Deployments(downscalerNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	if err != nil {
		return false, err.Error()
	}

	return deploy.Status.ReadyReplicas >= 1, fmt.Sprintf("%d ready", deploy.Status.ReadyReplicas)
}

// stsPodsHave holds once the pods a StatefulSet creates have what the test changed.
func stsPodsHave(name, what string, has func(corev1.PodTemplateSpec) bool) check {
	return check{
		name: fmt.Sprintf("StatefulSet %s creates pods with %s", name, what),
		ok: func(ctx context.Context) (bool, string) {
			sts, err := getSts(ctx, name)
			if err != nil {
				return false, err.Error()
			}

			if has(sts.Spec.Template) {
				return true, "present"
			}

			return false, "missing"
		},
	}
}

// stsUpdated holds once every pod of a StatefulSet runs its latest version.
func stsUpdated(name string) check {
	return check{
		name: fmt.Sprintf("StatefulSet %s has updated every pod", name),
		ok: func(ctx context.Context) (bool, string) {
			sts, err := getSts(ctx, name)
			if err != nil {
				return false, err.Error()
			}

			want := *sts.Spec.Replicas
			current := sts.Status.ObservedGeneration == sts.Generation

			return current && want > 0 && sts.Status.UpdatedReplicas == want, fmt.Sprintf("%d/%d updated", sts.Status.UpdatedReplicas, want)
		},
	}
}

// logged holds once one of the downscaler pods has logged text.
func logged(text string) check {
	return check{
		name: fmt.Sprintf("the downscaler logged %q", text),
		ok: func(ctx context.Context) (bool, string) {
			logs, err := downscalerLogs(ctx)
			if err != nil {
				return false, err.Error()
			}

			return strings.Contains(logs, text), "not in its log"
		},
	}
}

// newestDownscalerPod is the most recently created downscaler pod, or "" if none.
func newestDownscalerPod(ctx context.Context) (string, error) {
	pods, err := k8s.kube.CoreV1().Pods(downscalerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "application=" + deploymentName,
	})
	if err != nil {
		return "", fmt.Errorf("list downscaler pods: %w", err)
	}

	var (
		newest  string
		created time.Time
	)

	for _, pod := range pods.Items {
		if !strings.HasPrefix(pod.Name, deploymentName) || pod.Status.Phase == corev1.PodPending {
			continue
		}

		if pod.CreationTimestamp.After(created) {
			newest, created = pod.Name, pod.CreationTimestamp.Time
		}
	}

	return newest, nil
}

// downscalerLogs is the log of every downscaler pod that has started. Only one
// of them scans at a time.
func downscalerLogs(ctx context.Context) (string, error) {
	pods, err := downscalerPods(ctx)
	if err != nil {
		return "", err
	}

	var all strings.Builder

	for i := range pods {
		if pods[i].Status.Phase == corev1.PodPending {
			continue
		}

		logs, err := podLogs(ctx, pods[i].Name)
		if err != nil {
			return "", err
		}

		all.WriteString(logs)
	}

	return all.String(), nil
}

func podLogs(ctx context.Context, pod string) (string, error) {
	logs, err := k8s.kube.CoreV1().Pods(downscalerNamespace).GetLogs(pod, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("read the log of pod %s: %w", pod, err)
	}

	return string(logs), nil
}

// patchNamespaceAnnotations sets each annotation, or removes it when its value is nil.
func patchNamespaceAnnotations(ctx context.Context, annotations map[string]any) error {
	patch, err := mergeAnnotations(annotations)
	if err != nil {
		return err
	}

	return k8s.client.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}, patch)
}

// mergeAnnotations builds a merge patch that sets each annotation, or removes it when its value is nil.
func mergeAnnotations(annotations map[string]any) (ctrlclient.Patch, error) {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return nil, fmt.Errorf("marshal patch: %w", err)
	}

	return ctrlclient.RawPatch(types.MergePatchType, patch), nil
}

func patchCRAnnotations(ctx context.Context, gvk schema.GroupVersionKind, name string, annotations map[string]any) error {
	patch, err := mergeAnnotations(annotations)
	if err != nil {
		return err
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(testNamespace)
	obj.SetName(name)

	return k8s.client.Patch(ctx, obj, patch)
}

// patchCR merges patch into a custom resource. A nil value removes its field.
func patchCR(ctx context.Context, gvk schema.GroupVersionKind, name string, patch map[string]any) error {
	body, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal patch: %w", err)
	}

	obj, err := getCR(ctx, gvk, name)
	if err != nil {
		return err
	}

	return k8s.client.Patch(ctx, obj, ctrlclient.RawPatch(types.MergePatchType, body))
}

// snapshot captures every value a scan could change, to compare between scans.
func snapshot(ctx context.Context) map[string]string {
	state := map[string]string{}

	for _, target := range allTargets() {
		obj, err := getCR(ctx, target.gvk, target.name)
		Expect(err).NotTo(HaveOccurred())

		// Each kind has one of these.
		for _, field := range []string{"replicas", "clusterSize", "members", "instances"} {
			if value, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", field); found {
				state[target.String()+" spec."+field] = fmt.Sprint(value)
			}
		}

		for _, annotation := range []string{
			originalReplicas, eckPause, cnpgHibernation, redisSkip, redisReplicationSkip, redisSentinelSkip,
		} {
			state[target.String()+" "+annotation] = obj.GetAnnotations()[annotation]
		}
	}

	statefulSets, err := k8s.kube.AppsV1().StatefulSets(testNamespace).List(ctx, metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())

	for _, sts := range statefulSets.Items {
		state["StatefulSet/"+sts.Name] = fmt.Sprintf("%d %s", *sts.Spec.Replicas, sts.Annotations[originalReplicas])
	}

	deployments, err := k8s.kube.AppsV1().Deployments(testNamespace).List(ctx, metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())

	for _, deploy := range deployments.Items {
		state["Deployment/"+deploy.Name] = fmt.Sprintf("%d %s", *deploy.Spec.Replicas, deploy.Annotations[originalReplicas])
	}

	return state
}

// noOriginalAnnotations holds when no workload in the test namespace still
// carries the original-replicas annotation.
func noOriginalAnnotations(ctx context.Context) (bool, string) {
	var left []string

	for _, target := range allTargets() {
		obj, err := getCR(ctx, target.gvk, target.name)
		if err != nil {
			return false, err.Error()
		}

		if _, ok := obj.GetAnnotations()[originalReplicas]; ok {
			left = append(left, target.String())
		}
	}

	statefulSets, err := k8s.kube.AppsV1().StatefulSets(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err.Error()
	}

	for _, sts := range statefulSets.Items {
		// Operators copy annotations from their custom resources and never remove
		// them, so only the downscaler's own writes count here.
		if _, ok := sts.Annotations[originalReplicas]; ok && downscalerWroteAnnotation(sts.ManagedFields, originalReplicas) {
			left = append(left, "StatefulSet/"+sts.Name)
		}
	}

	deployments, err := k8s.kube.AppsV1().Deployments(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err.Error()
	}

	for _, deploy := range deployments.Items {
		if _, ok := deploy.Annotations[originalReplicas]; ok {
			left = append(left, "Deployment/"+deploy.Name)
		}
	}

	return len(left) == 0, "still annotated: " + strings.Join(left, ", ")
}

// downscalerFieldManager is the field manager the downscaler's updates are recorded under.
const downscalerFieldManager = "gokubedownscaler"

// downscalerWroteAnnotation reports whether the downscaler's field manager owns
// the annotation key, as opposed to an operator that copied it from its
// custom resource.
func downscalerWroteAnnotation(fields []metav1.ManagedFieldsEntry, key string) bool {
	for _, entry := range fields {
		if entry.Manager != downscalerFieldManager || entry.FieldsV1 == nil {
			continue
		}

		var owned struct {
			Metadata struct {
				Annotations map[string]any `json:"f:annotations"`
			} `json:"f:metadata"`
		}

		if err := json.Unmarshal(entry.FieldsV1.Raw, &owned); err != nil {
			continue
		}

		if _, ok := owned.Metadata.Annotations["f:"+key]; ok {
			return true
		}
	}

	return false
}

// diffSnapshots lists every value that differs between two snapshots.
func diffSnapshots(before, after map[string]string) []string {
	var changed []string

	for key, was := range before {
		if now, ok := after[key]; !ok || now != was {
			changed = append(changed, fmt.Sprintf("%s: %q → %q", key, was, now))
		}
	}

	for key, now := range after {
		if _, ok := before[key]; !ok {
			changed = append(changed, fmt.Sprintf("%s: new %q", key, now))
		}
	}

	sort.Strings(changed)

	return changed
}
