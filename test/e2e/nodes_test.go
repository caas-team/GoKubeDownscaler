//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
)

// In the HA setup every copy of a service runs on its own node, as it would in
// production. The tests check that, and their output says which node each pod
// starts on and goes away from.

var errTooFewNodes = errors.New("not enough worker nodes")

// checkNodes lists the nodes, and stops the run when a copy of each service
// could not get a node of its own.
func checkNodes(ctx context.Context) error {
	nodes, err := k8s.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}

	workers := []string{}

	for i := range nodes.Items {
		node := &nodes.Items[i]
		if reason := whyUnusable(node); reason != "" {
			progress("node %s: not used, because %s", node.Name, reason)
			continue
		}

		progress("node %s: takes pods, %s CPUs and %s memory", node.Name,
			node.Status.Allocatable.Cpu(), node.Status.Allocatable.Memory())

		workers = append(workers, node.Name)
	}

	if len(workers) < int(active.copies) {
		return fmt.Errorf("%w: the %s setup keeps the copies of a service on different nodes, so it needs %d that take pods, but this cluster has %d",
			errTooFewNodes, active.name, active.copies, len(workers))
	}

	return nil
}

// whyUnusable says why ordinary pods can't run on a node, or "" when they can.
func whyUnusable(node *corev1.Node) string {
	if node.Spec.Unschedulable {
		return "it is cordoned"
	}

	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectPreferNoSchedule {
			return "it has the taint " + taint.Key
		}
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return ""
		}
	}

	return "it is not ready"
}

// owns says whether a pod belongs to the target: operators start every pod's
// name with the name of its custom resource.
func (t target) owns(pod *corev1.Pod) bool {
	return strings.HasPrefix(pod.Name, t.name+"-")
}

// runningPods is every pod in the test namespace that belongs to one of the
// targets, without those that ran to the end, such as a database's first setup.
func runningPods(ctx context.Context, targets ...target) ([]corev1.Pod, error) {
	pods, err := k8s.kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the pods in %s: %w", testNamespace, err)
	}

	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.Status.Phase == corev1.PodSucceeded ||
			!slices.ContainsFunc(targets, func(t target) bool { return t.owns(&pod) })
	}), nil
}

// podsGone holds once none of the targets has a pod left on any node.
func podsGone(targets ...target) check {
	return check{
		name: podNames(targets) + " pods are gone from every node",
		ok: func(ctx context.Context) (bool, string) {
			pods, err := runningPods(ctx, targets...)
			if err != nil {
				return false, err.Error()
			}

			return len(pods) == 0, "still there: " + places(pods)
		},
	}
}

// hasItsPods holds when the target has exactly as many pods as the setup says,
// each on its own node. A target can own two sets of pods, such as Redis servers
// and their Sentinels, so each set is counted by itself.
func hasItsPods(t target) check {
	want := int(active.copies)
	if t.gvk == redisGVK {
		want = 1 // this kind is always a single server
	}

	return check{
		name: fmt.Sprintf("%s has %d pod(s), each on its own node", t, want),
		ok: func(ctx context.Context) (bool, string) {
			pods, err := runningPods(ctx, t)
			if err != nil {
				return false, err.Error()
			}

			count := map[string]int{}
			used := map[string]bool{}

			for i := range pods {
				owner := metav1.GetControllerOf(&pods[i])
				if owner == nil || pods[i].Spec.NodeName == "" {
					return false, places(pods)
				}

				set := owner.Kind + "/" + owner.Name
				place := set + " on " + pods[i].Spec.NodeName

				if used[place] {
					return false, places(pods)
				}

				used[place] = true
				count[set]++
			}

			for _, n := range count {
				if n != want {
					return false, places(pods)
				}
			}

			return len(pods) > 0, places(pods)
		},
	}
}

func podNames(targets []target) string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.name)
	}

	return strings.Join(names, ", ")
}

// places lists the pods with their nodes.
func places(pods []corev1.Pod) string {
	list := make([]string, 0, len(pods))
	for i := range pods {
		list = append(list, pods[i].Name+" on "+nodeOf(&pods[i]))
	}

	return strings.Join(list, ", ")
}

func nodeOf(pod *corev1.Pod) string {
	if pod.Spec.NodeName == "" {
		return "no node yet"
	}

	return pod.Spec.NodeName
}

// showNodes writes which node each of the targets' pods is on.
func showNodes(ctx context.Context, targets ...target) {
	GinkgoHelper()

	pods, err := runningPods(ctx, targets...)
	Expect(err).NotTo(HaveOccurred())

	By("where the pods are now")

	for i := range pods {
		progress("pod %s is on %s", pods[i].Name, nodeOf(&pods[i]))
	}
}

// showPodChanges writes a line whenever a pod of one of the targets starts, gets
// ready, stops or goes away, with its node. Without targets it does so for every
// pod in the test namespace. It returns a function that stops it.
func showPodChanges(targets ...target) (stop func()) {
	GinkgoHelper()

	// It outlives the step that starts it, so it can't use that step's context.
	ctx, cancel := context.WithCancel(context.Background())
	factory := informers.NewSharedInformerFactoryWithOptions(k8s.kube, 0, informers.WithNamespace(testNamespace))
	pods := factory.Core().V1().Pods().Informer()

	wanted := func(pod *corev1.Pod) bool {
		return len(targets) == 0 || slices.ContainsFunc(targets, func(t target) bool { return t.owns(pod) })
	}

	show := func(before, after *corev1.Pod) {
		for _, change := range podChanges(before, after) {
			progress("pod %s %s", after.Name, change)
		}
	}

	_, err := pods.AddEventHandler(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc: func(obj any, alreadyThere bool) {
			if pod, ok := obj.(*corev1.Pod); ok && !alreadyThere && wanted(pod) {
				show(&corev1.Pod{}, pod)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			before, wasPod := oldObj.(*corev1.Pod)
			after, isPod := newObj.(*corev1.Pod)

			if !wasPod || !isPod || !wanted(after) {
				return
			}

			// Deleted and created again under the same name.
			if before.UID != after.UID {
				progress("pod %s is gone from %s", before.Name, nodeOf(before))

				before = &corev1.Pod{}
			}

			show(before, after)
		},
		DeleteFunc: func(obj any) {
			if missed, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = missed.Obj
			}

			if pod, ok := obj.(*corev1.Pod); ok && wanted(pod) {
				progress("pod %s is gone from %s", pod.Name, nodeOf(pod))
			}
		},
	})

	stop = func() {
		cancel()
		factory.Shutdown()
	}

	if err != nil {
		stop()
		Expect(err).NotTo(HaveOccurred())
	}

	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	return stop
}

// podChanges says what happened to a pod between two versions of it.
func podChanges(before, after *corev1.Pod) []string {
	changes := []string{}

	if why := noNodeBecause(after); why != "" && why != noNodeBecause(before) {
		changes = append(changes, "has no node yet: "+why)
	}

	if before.Spec.NodeName == "" && after.Spec.NodeName != "" {
		changes = append(changes, "is starting on "+after.Spec.NodeName)
	}

	if !isReady(before) && isReady(after) {
		changes = append(changes, "is ready on "+after.Spec.NodeName)
	}

	if before.DeletionTimestamp == nil && after.DeletionTimestamp != nil {
		changes = append(changes, "is stopping on "+nodeOf(after))
	}

	return changes
}

// noNodeBecause is why Kubernetes can't find a node for a pod, or "".
func noNodeBecause(pod *corev1.Pod) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return condition.Message
		}
	}

	return ""
}
