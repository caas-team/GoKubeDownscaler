//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These tests annotate the namespace, so they scale every service and run on
// their own after the others. They go on after a failure, since most of them
// still say something useful.
var _ = Describe("The whole namespace "+active.title, Serial, Ordered, ContinueOnFailure, func() {
	BeforeAll(func(ctx SpecContext) {
		DeferCleanup(showPodChanges())

		DeferCleanup(func(ctx SpecContext) { Expect(deleteObjects(ctx, lateServices)).To(Succeed()) }, NodeTimeout(removeTimeout))

		DeferCleanup(func(ctx SpecContext) {
			Expect(patchNamespaceAnnotations(ctx, map[string]any{
				forceDowntime: nil, forceUptime: nil, downtime: nil,
			})).To(Succeed())
		})
	})

	It("didn't change other services when we scaled one", func(ctx SpecContext) {
		why("Scaling one service must not touch the others")

		for name, generation := range shared.Generations {
			By("Deployment " + name + " is unchanged")
			Expect(getDeployment(ctx, name).Generation).To(Equal(generation))
		}
	})

	It("has a healthy downscaler with all the permissions it needs", func(ctx SpecContext) {
		why("A missing permission means a service never scales")

		pod, err := newestDownscalerPod(ctx)
		Expect(err).NotTo(HaveOccurred())

		get := func(port, path string) string {
			GinkgoHelper()
			By("GET " + path + " on port " + port)

			body, err := k8s.kube.CoreV1().Pods(downscalerNamespace).ProxyGet("http", pod, port, path, nil).DoRaw(ctx)
			Expect(err).NotTo(HaveOccurred())

			return string(body)
		}

		get(healthPort, "/healthz")
		get(healthPort, "/readyz")
		Expect(strings.Contains(get(metricsPort, "/metrics"), "kubedownscaler_cycle_executions_total")).
			To(BeTrue(), "/metrics has no kubedownscaler_cycle_executions_total")

		By("the downscaler's log has no \"forbidden\" errors")

		logs, err := podLogs(ctx, pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(strings.ToLower(logs), "forbidden")).To(BeZero())
	})

	It("scales every service down together", func(ctx SpecContext) {
		why("This is what happens every evening")
		annotateNamespace(ctx, map[string]any{forceDowntime: "true", forceUptime: nil})
		waitFor(ctx, scaleTimeout, everythingDown()...)
		waitFor(ctx, scaleTimeout, single(podsGone(allTargets()...)))
	})

	It("keeps an excluded service running when everything else scales down", func(ctx SpecContext) {
		why("One service may be needed all night")

		excluded := getDeployment(ctx, "web-excluded")
		Expect(*excluded.Spec.Replicas).To(BeEquivalentTo(1))
		Expect(excluded.Annotations).NotTo(HaveKey(originalReplicas))
	})

	// The operator copies its custom resource's annotations onto this StatefulSet,
	// so original-replicas can be there. What matters is that the downscaler did
	// not write it. The downscaler scales the Redis, Elasticsearch and MongoDB
	// StatefulSets as children of their custom resources, so they don't count here.
	It("lets the RabbitMQ operator scale its own pods", func(ctx SpecContext) {
		why("Otherwise the two would work against each other")

		sts, err := getSts(ctx, "rabbit-server")
		Expect(err).NotTo(HaveOccurred())
		Expect(downscalerWroteAnnotation(sts.ManagedFields, originalReplicas)).
			To(BeFalse(), "the downscaler scaled StatefulSet rabbit-server itself")
	})

	It("leaves scaled down services alone on every later scan", func(ctx SpecContext) {
		why("The downscaler keeps scanning all night")
		// The Redis operator can finish work it had already started, and start
		// pods again once. The next scan puts that right.
		settles(ctx, everythingDown()...)

		before := snapshot(ctx)

		By(fmt.Sprintf("all %d tracked values stay the same for three scans", len(before)))
		Consistently(ctx, func(g Gomega) {
			g.Expect(diffSnapshots(before, snapshot(ctx))).To(BeEmpty())
		}).WithTimeout(3 * scanInterval).WithPolling(scanInterval).Should(Succeed())
	})

	staysDownWhateverHappens()

	It("brings every service back healthy together", func(ctx SpecContext) {
		why("This is what happens every morning")
		annotateNamespace(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, everythingUp()...)

		// The operators now apply what changed during downtime.
		for _, name := range append(redisStatefulSets(), elasticStatefulSet) {
			waitFor(ctx, readyTimeout, single(stsUpdated(name)))
		}

		// The services created during downtime have to come up too.
		waitFor(ctx, readyTimeout, singles(
			deploymentReady("web-late"), deploymentReady("web-typo"), stsReady("Redis", lateRedis.name))...)
		waitFor(ctx, readyTimeout, single(check{"all pods in " + testNamespace + " are ready again", podsReady}))
		waitFor(ctx, readyTimeout, everythingHealthy()...)
		showNodes(ctx, allTargets()...)
	})

	It("loses no data in any service", func(ctx SpecContext) {
		why("Losing data is the worst thing we could do")
		waitFor(ctx, dataTimeout, dataOf("")...)
	})

	It("keeps services up when we stop forcing them to stay on", func(ctx SpecContext) {
		why("Ending an override shouldn't scale or restart anything")

		expected := everythingUp()
		redisRevisions := stsRevisions(ctx, redisStatefulSets())

		// The Redis operator copies a changed annotation to the pods and restarts them.
		for _, name := range redisStatefulSets() {
			expected = append(expected, single(stsRevisionIs(name, redisRevisions[name])))
		}

		annotateNamespace(ctx, map[string]any{forceUptime: nil})
		staysTrue(ctx, expected...)
	})

	// Nothing changes the annotation, so only the end of the downtime can wake them.
	It("scales down and comes back on a schedule, with nobody touching it", func(ctx SpecContext) {
		why("This is how most people will use it")
		annotateNamespace(ctx, map[string]any{downtime: downtimeFromNow(90 * time.Second)})
		waitFor(ctx, scaleTimeout, everythingDown()...)

		By("the downtime ends")
		waitFor(ctx, scaleTimeout, everythingUp()...)

		annotateNamespace(ctx, map[string]any{downtime: nil})
	})

	It("has every service healthy, with its data, after the schedule brought them back", func(ctx SpecContext) {
		why("They have to work in the morning")
		waitFor(ctx, readyTimeout, everythingHealthy()...)
		waitFor(ctx, dataTimeout, dataOf("")...)
	})

	It("didn't crash the downscaler during any of this", func(ctx SpecContext) {
		why("A crash that fixes itself is easy to miss")
		expectNoDownscalerRestarts(ctx)
	})
})

func annotateNamespace(ctx context.Context, annotations map[string]any) {
	GinkgoHelper()
	By("namespace " + testNamespace + ": " + describeAnnotations(annotations))
	Expect(patchNamespaceAnnotations(ctx, annotations)).To(Succeed())
}

// downtimeFromNow is a daily downtime that has started and lasts at least d.
// It ends on a whole minute, the smallest step a schedule has.
func downtimeFromNow(d time.Duration) string {
	now := time.Now().UTC()
	end := now.Add(d).Truncate(time.Minute).Add(time.Minute)

	return fmt.Sprintf("Mon-Sun %s-%s UTC", now.Add(-time.Minute).Format("15:04"), end.Format("15:04"))
}
