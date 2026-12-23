//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// These tests cover what can happen in a cluster while everything is scaled
// down. They are part of the whole namespace tests, between the evening and the
// morning (namespace_test.go), and nothing else may run meanwhile: every
// namespace shares the operators they restart.

const lateServices = "late.yaml"

// lateRedis is one of the services the tests create during downtime.
var lateRedis = target{redisGVK, "redis-late"}

func staysDownWhateverHappens() {
	It("stays down when the operators restart", func(ctx SpecContext) {
		why("An operator that starts looks at every service again")

		before := snapshot(ctx)

		restartOperators(ctx)
		settles(ctx, append(everythingDown(), single(podsGone(allTargets()...)))...)
		Expect(diffSnapshots(before, snapshot(ctx))).To(BeEmpty())
	})

	It("stays down when the second downscaler takes over", func(ctx SpecContext) {
		why("The one that takes over has to carry on, not start again")
		needsOwnInstallation()
		// With the health check, Kubernetes restarts a frozen downscaler at about
		// the time the other one takes over, so either could be the active one.
		install(ctx, &installation{replicas: "2", noHealthCheck: true})
		settles(ctx, everythingDown()...)

		before := snapshot(ctx)
		first := activeDownscaler(ctx)

		By("stop " + first)
		Expect(k8s.kube.CoreV1().Pods(downscalerNamespace).Delete(ctx, first, metav1.DeleteOptions{})).To(Succeed())

		// It hands over before it exits, so this is quick.
		second := takenOverFrom(ctx, first)

		staysTrue(ctx, everythingDown()...)
		Expect(diffSnapshots(before, snapshot(ctx))).To(BeEmpty())

		By("wait until there are two downscalers again")
		Expect(waitForReady(ctx, deployment(downscalerNamespace, deploymentName))).To(Succeed())

		// Freezing it is like losing its node: it can't hand over, so the other
		// one has to wait until the lease runs out.
		signalDownscaler(ctx, second, "STOP")
		third := takenOverFrom(ctx, second)

		staysTrue(ctx, everythingDown()...)

		// It still thinks it is the active one, until it can't renew the lease.
		signalDownscaler(ctx, second, "CONT")
		waitUntilRestarted(ctx, second)

		// Kubernetes starts it again, and it carries on.
		signalDownscaler(ctx, third, "KILL")
		waitUntilRestarted(ctx, third)
		activeDownscaler(ctx)

		settles(ctx, everythingDown()...)
		Expect(diffSnapshots(before, snapshot(ctx))).To(BeEmpty())

		// Those restarts were ours.
		restarts, err := downscalerRestarts(ctx)
		Expect(err).NotTo(HaveOccurred())

		shared.Restarts = restarts
	})

	// Applying the file is what both of them do: it puts back every setting in
	// Git, the replicas too, and leaves the downscaler's annotations. Earlier
	// tests changed some settings, so this also changes those during downtime.
	It("scales down again after Argo CD or Flux put the replicas back", func(ctx SpecContext) {
		why("They undo every change that isn't in Git")

		before, err := getCR(ctx, rabbitmqClusterGVK, "rabbit")
		Expect(err).NotTo(HaveOccurred())

		Expect(applyFile(ctx, testdata(active.namespaceFile), testNamespace)).To(Succeed())

		down := append(singles(
			crInt(rabbitmqClusterGVK, "rabbit", 0, "spec", "replicas"),
			crInt(mongoDBCommunityGVK, "mongo", 0, "spec", "members"),
			deploymentAt("web", 0),
		), single(podsGone(allTargets()...)))

		waitFor(ctx, scaleTimeout, down...)
		settlesWithin(ctx, scaleTimeout, down...)

		after, err := getCR(ctx, rabbitmqClusterGVK, "rabbit")
		Expect(err).NotTo(HaveOccurred())
		Expect(after.GetGeneration()).To(BeNumerically(">=", before.GetGeneration()+2),
			"applying the file didn't change the replicas, so this tested nothing")
	})

	It("scales down services that are created during downtime", func(ctx SpecContext) {
		why("People deploy new services in the evening too")
		Expect(applyFile(ctx, testdata(lateServices), testNamespace)).To(Succeed())

		down := append(singles(
			deploymentAt("web-late", 0),
			crAnnotation(lateRedis.gvk, lateRedis.name, redisSkip, "true"),
		), single(podsGone(lateRedis)))

		waitFor(ctx, scaleTimeout, down...)
		settlesWithin(ctx, scaleTimeout, down...)
	})

	It("leaves a service with a typo in its schedule running", func(ctx SpecContext) {
		why("We can't know what they meant, and the others must not suffer")
		waitFor(ctx, scaleTimeout, single(logged("failed to parse workload scope from annotations")))
		waitFor(ctx, scaleTimeout, single(deploymentReady("web-typo")))
		staysTrue(ctx, single(deploymentAt("web-typo", 1)), single(podsGone(allTargets()...)))
	})
}

// restartOperators replaces the pods of every operator, and waits for the new ones.
func restartOperators(ctx context.Context) {
	GinkgoHelper()

	for _, operator := range operators() {
		By("restart the operator " + operator.namespace + "/" + operator.name)

		pods, err := podsOf(ctx, operator)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods).NotTo(BeEmpty())

		for name := range pods {
			Expect(k8s.kube.CoreV1().Pods(operator.namespace).Delete(ctx, name, metav1.DeleteOptions{})).To(Succeed())
		}

		// Until the old pods are gone, the operator still looks ready.
		Eventually(ctx, func(g Gomega, ctx context.Context) {
			now, err := podsOf(ctx, operator)
			g.Expect(err).NotTo(HaveOccurred())

			for name, uid := range pods {
				g.Expect(now[name]).NotTo(Equal(uid), "pod %s is still there", name)
			}
		}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Succeed())
	}

	Expect(waitForReady(ctx, operators()...)).To(Succeed())
}

// podsOf is the name and id of every pod of an operator. A StatefulSet's new
// pod has the old one's name.
func podsOf(ctx context.Context, operator workload) (map[string]types.UID, error) {
	var selector *metav1.LabelSelector

	if operator.kind == "statefulset" {
		sts, err := k8s.kube.AppsV1().StatefulSets(operator.namespace).Get(ctx, operator.name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}

		selector = sts.Spec.Selector
	} else {
		deploy, err := k8s.kube.AppsV1().Deployments(operator.namespace).Get(ctx, operator.name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}

		selector = deploy.Spec.Selector
	}

	list, err := k8s.kube.CoreV1().Pods(operator.namespace).List(ctx, metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(selector)})
	if err != nil {
		return nil, err
	}

	pods := map[string]types.UID{}
	for i := range list.Items {
		pods[list.Items[i].Name] = list.Items[i].UID
	}

	return pods, nil
}

// leaseHolder is the name of the downscaler pod that scans, or "" if none does yet.
func leaseHolder(ctx context.Context) (string, error) {
	lease, err := k8s.kube.CoordinationV1().Leases(downscalerNamespace).Get(ctx, "downscaler-lease", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read the downscaler's lease: %w", err)
	}

	if lease.Spec.HolderIdentity == nil {
		return "", nil
	}

	return *lease.Spec.HolderIdentity, nil
}

// activeDownscaler waits until one of the running downscalers holds the lease.
func activeDownscaler(ctx context.Context) string {
	GinkgoHelper()

	var holder string

	Eventually(ctx, func(gomega Gomega, ctx context.Context) {
		var err error

		holder, err = leaseHolder(ctx)
		gomega.Expect(err).NotTo(HaveOccurred())

		pods, err := downscalerPods(ctx)
		gomega.Expect(err).NotTo(HaveOccurred())
		gomega.Expect(slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
			return pod.Name == holder && pod.DeletionTimestamp == nil
		})).To(BeTrue(), "%q holds the lease, and that isn't a running downscaler", holder)
	}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Succeed())

	return holder
}

// takenOverFrom waits until another downscaler holds the lease and has scanned
// everything, and returns its name.
func takenOverFrom(ctx context.Context, old string) string {
	GinkgoHelper()

	var holder string

	Eventually(ctx, func(g Gomega, ctx context.Context) {
		var err error

		holder, err = leaseHolder(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(holder).NotTo(Or(BeEmpty(), Equal(old)))
	}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Succeed())

	By(holder + " took over")
	Eventually(ctx, func(ctx context.Context) (string, error) { return podLogs(ctx, holder) }).
		WithTimeout(scaleTimeout).WithPolling(checkInterval).
		Should(ContainSubstring("successfully scanned all workloads"))

	return holder
}

// signalDownscaler sends a signal to the downscaler in a pod. Its image has no
// shell, and nothing inside a container can freeze or kill its main process, so
// a pod that sees every process on the node does it.
func signalDownscaler(ctx context.Context, name, signal string) {
	GinkgoHelper()
	By("send " + signal + " to " + name)

	pod, err := k8s.kube.CoreV1().Pods(downscalerNamespace).Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(pod.Status.ContainerStatuses).NotTo(BeEmpty())

	_, container, _ := strings.Cut(pod.Status.ContainerStatuses[0].ContainerID, "://")
	Expect(container).NotTo(BeEmpty())

	script := fmt.Sprintf(`sent=1
for process in /proc/[0-9]*; do
  if grep -qs %s "$process/cgroup"; then kill -%s "${process#/proc/}" && sent=0; fi
done
exit $sent`, container, signal)

	pods := k8s.kube.CoreV1().Pods(downscalerNamespace)
	sender, err := pods.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "send-signal-"},
		Spec: corev1.PodSpec{
			NodeName:      pod.Spec.NodeName,
			HostPID:       true,
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "send-signal",
				Image:           "quay.io/opstree/redis:v8.2.9", // the services use it too
				Command:         []string{"sh", "-c", script},
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true), RunAsUser: ptr.To(int64(0))},
			}},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())

	Eventually(ctx, func(ctx context.Context) (corev1.PodPhase, error) {
		now, err := pods.Get(ctx, sender.Name, metav1.GetOptions{})
		if err != nil {
			return "", err
		}

		return now.Status.Phase, nil
	}).WithTimeout(scaleTimeout).WithPolling(checkInterval).
		Should(Or(Equal(corev1.PodSucceeded), Equal(corev1.PodFailed)))

	done, err := pods.Get(ctx, sender.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(done.Status.Phase).To(Equal(corev1.PodSucceeded), "found no process of %s to signal", name)
	Expect(pods.Delete(ctx, sender.Name, metav1.DeleteOptions{})).To(Succeed())
}

// waitUntilRestarted waits until Kubernetes started a downscaler again.
func waitUntilRestarted(ctx context.Context, name string) {
	GinkgoHelper()
	By("wait until " + name + " has restarted")

	Eventually(ctx, func(g Gomega, ctx context.Context) {
		pod, err := k8s.kube.CoreV1().Pods(downscalerNamespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(restartCount(pod)).To(BeNumerically(">", 0))
		g.Expect(pod.Status.ContainerStatuses).To(HaveEach(HaveField("Ready", true)))
	}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Succeed())
}
