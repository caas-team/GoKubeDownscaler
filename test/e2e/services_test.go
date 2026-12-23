//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests scale one kind of service on its own, through annotations on its
// custom resources. They also cover what its operator can't do or does
// differently, where the downscaler must never leave a service stuck or half
// scaled down. Each Describe can run at the same time as the others. Inside one,
// each test starts from the state the previous one left, so they run in order
// and stop at the first failure.

// rabbitBeforeZero is where the RabbitMQ operator records the replicas a
// cluster had before it was scaled to 0. From 0 it accepts no other count.
const rabbitBeforeZero = "rabbitmq.com/before-zero-replicas-configured"

func (s service) annotate(ctx context.Context, annotations map[string]any) {
	GinkgoHelper()

	for _, t := range s.targets {
		By(fmt.Sprintf("%s: %s", t, describeAnnotations(annotations)))
		Expect(patchCRAnnotations(ctx, t.gvk, t.name, annotations)).To(Succeed())
	}
}

// notScaled is every service still up, without a trace of a scale down.
func (s service) notScaled() []checkGroup {
	groups := s.up()
	for _, t := range s.targets {
		groups = append(groups, single(crAnnotation(t.gvk, t.name, originalReplicas, "")))
	}

	return groups
}

// waitHealthy waits until the services are healthy, and shows which node each pod is on.
func (s service) waitHealthy(ctx context.Context) {
	GinkgoHelper()

	waitFor(ctx, readyTimeout, s.health())
	showNodes(ctx, s.targets...)
}

func (s service) waitHealthyWithData(ctx context.Context) {
	GinkgoHelper()

	s.waitHealthy(ctx)
	waitFor(ctx, dataTimeout, dataOf(s.operator)...)
}

// scales are the tests every kind of service has. They also leave the services
// without the tests' annotations at the end, whatever happened.
func (s service) scales() {
	GinkgoHelper()

	BeforeAll(func() {
		DeferCleanup(showPodChanges(s.targets...))
		DeferCleanup(func(ctx SpecContext) {
			for _, t := range s.targets {
				// First stop asking for downtime, so that nothing scales down now.
				Expect(patchCRAnnotations(ctx, t.gvk, t.name, map[string]any{forceDowntime: nil})).To(Succeed())
				Expect(patchCRAnnotations(ctx, t.gvk, t.name, map[string]any{
					forceUptime: nil, exclude: nil, downscaleReplicas: nil,
				})).To(Succeed())
			}
		})
	})

	It("scales down to zero when we ask for downtime", func(ctx SpecContext) {
		why("Services nobody is using shouldn't be running")
		s.annotate(ctx, map[string]any{forceDowntime: "true"})
		waitFor(ctx, scaleTimeout, s.down()...)
		waitFor(ctx, scaleTimeout, single(podsGone(s.targets...)))
	})

	It("comes back healthy when we need it again", func(ctx SpecContext) {
		why("Pods running isn't enough, the service has to work")
		s.annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, s.up()...)
		s.waitHealthy(ctx)
	})

	It("loses no data after scaling down and back up", func(ctx SpecContext) {
		why("Losing data is the worst thing we could do")
		waitFor(ctx, dataTimeout, dataOf(s.operator)...)
		s.annotate(ctx, map[string]any{forceUptime: nil})
	})
}

func (s service) staysUpWhileExcluded() {
	GinkgoHelper()

	It("stays up during downtime when it is excluded", func(ctx SpecContext) {
		why("Some services have to run all night")
		s.annotate(ctx, map[string]any{exclude: "true", forceDowntime: "true"})
		staysTrue(ctx, s.notScaled()...)

		// Stop asking for downtime first, and let the scans see that.
		s.annotate(ctx, map[string]any{forceDowntime: nil})
		staysTrue(ctx, s.notScaled()...)

		s.annotate(ctx, map[string]any{exclude: nil})
	})
}

// refusesDownTo1 asks for 1 replica during downtime. Elasticsearch and Redis are
// only safe at 0, so nothing about them may change.
func (s service) refusesDownTo1() {
	GinkgoHelper()

	It("stays as it is when asked to scale down to 1 instead of 0", func(ctx SpecContext) {
		why("Running only some of the copies isn't safe for this service")
		s.annotate(ctx, map[string]any{forceDowntime: "true", downscaleReplicas: "1"})

		for _, t := range s.targets {
			waitFor(ctx, scaleTimeout, single(logged(fmt.Sprintf(
				"refusing to scale down %s %s/%s: it can only be scaled down to 0 replicas, not to 1", t.gvk.Kind, testNamespace, t.name))))
		}

		staysTrue(ctx, s.notScaled()...)

		// Stop asking for downtime first: without the 1, it would scale down to 0.
		s.annotate(ctx, map[string]any{forceDowntime: nil})
		staysTrue(ctx, s.notScaled()...)

		s.annotate(ctx, map[string]any{downscaleReplicas: nil})
		waitFor(ctx, readyTimeout, s.health())
	})
}

// picksUpChanges changes the services' settings while they are scaled down. The
// operator holds the change back until the wake, and then applies it while the
// downscaler restores the replicas.
func (s service) picksUpChanges(statefulSets []string, change func(ctx context.Context) error, changed ...check) {
	GinkgoHelper()

	It("comes back with the new settings after a change during downtime", func(ctx SpecContext) {
		why("People deploy in the evening too")
		s.annotate(ctx, map[string]any{forceDowntime: "true"})

		// Work the operator started before the scale down can still bring a pod
		// back once. Let that pass, so what happens next is because of the change.
		down := append(s.down(), single(podsGone(s.targets...)))
		waitFor(ctx, scaleTimeout, down...)
		settlesWithin(ctx, scaleTimeout, down...)

		By("change its settings")
		Expect(change(ctx)).To(Succeed())
		staysTrue(ctx, down...)

		s.annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, s.up()...)
		waitFor(ctx, scaleTimeout, singles(changed...)...)

		for _, name := range statefulSets {
			waitFor(ctx, readyTimeout, single(stsUpdated(name)))
		}

		s.waitHealthyWithData(ctx)
		s.annotate(ctx, map[string]any{forceUptime: nil})
	})
}

var _ = Describe("RabbitMQ "+active.title, Ordered, func() {
	rabbit := rabbitmq()

	rabbit.scales()

	// The downscaler scales it down again and saves the new count, which the
	// operator would reject on wake, so the previous count must come back.
	It("comes back with its original replicas if someone changed the number during downtime", func(ctx SpecContext) {
		why("RabbitMQ won't start with a different number")

		changed := active.copies + 2

		rabbit.annotate(ctx, map[string]any{forceDowntime: "true"})
		waitFor(ctx, scaleTimeout, rabbit.down()...)
		waitFor(ctx, scaleTimeout, single(crAnnotation(rabbitmqClusterGVK, "rabbit", rabbitBeforeZero, itoa(active.copies))))

		By(fmt.Sprintf("RabbitmqCluster rabbit: set spec.replicas=%d", changed))
		Expect(patchCR(ctx, rabbitmqClusterGVK, "rabbit", map[string]any{"spec": map[string]any{"replicas": changed}})).To(Succeed())

		// The saved count changes in the same update that scales it down again.
		waitFor(ctx, scaleTimeout, singles(
			crAnnotation(rabbitmqClusterGVK, "rabbit", originalReplicas, itoa(changed)),
			crInt(rabbitmqClusterGVK, "rabbit", 0, "spec", "replicas"))...)

		rabbit.annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, rabbit.notScaled()...)
		waitFor(ctx, scaleTimeout, single(logged("replicas were changed while the cluster was scaled down")))

		rabbit.waitHealthyWithData(ctx)
		rabbit.annotate(ctx, map[string]any{forceUptime: nil})
	})

	// The RabbitMQ operator would ignore these scale downs. The cluster would keep
	// running, so the downscaler must not act as if it were scaled down.
	refuses := func(ctx context.Context, reason string, annotations map[string]any) {
		GinkgoHelper()

		asked := map[string]any{forceDowntime: "true"}
		maps.Copy(asked, annotations)
		rabbit.annotate(ctx, asked)

		waitFor(ctx, scaleTimeout, single(logged("refusing to scale down RabbitmqCluster "+testNamespace+"/rabbit: "+reason)))
		staysTrue(ctx, rabbit.notScaled()...)

		// Stop asking for downtime before undoing what made the downscaler refuse.
		rabbit.annotate(ctx, map[string]any{forceDowntime: nil})
		staysTrue(ctx, rabbit.notScaled()...)

		if len(annotations) > 0 {
			rabbit.annotate(ctx, map[string]any{downscaleReplicas: nil})
		}
	}

	patchRabbit := func(ctx context.Context, what string, patch map[string]any) {
		GinkgoHelper()
		By("RabbitmqCluster rabbit: " + what)
		Expect(patchCR(ctx, rabbitmqClusterGVK, "rabbit", patch)).To(Succeed())
	}

	It("isn't marked as scaled down when its operator is told to ignore it", func(ctx SpecContext) {
		why("It would look scaled down but still be running")

		label := func(value any) map[string]any {
			return map[string]any{"metadata": map[string]any{"labels": map[string]any{"rabbitmq.com/pauseReconciliation": value}}}
		}

		DeferCleanup(func(ctx SpecContext) { patchRabbit(ctx, "remove the label", label(nil)) })
		patchRabbit(ctx, "label it rabbitmq.com/pauseReconciliation=true", label("true"))
		refuses(ctx, "the operator ignores changes to it while the label", nil)
	})

	It("isn't marked as scaled down when an override fixes its replicas", func(ctx SpecContext) {
		why("It would look scaled down but still be running")
		DeferCleanup(func(ctx SpecContext) {
			patchRabbit(ctx, "remove spec.override", map[string]any{"spec": map[string]any{"override": nil}})
		})
		patchRabbit(ctx, "set spec.override.statefulSet.spec.replicas", map[string]any{"spec": map[string]any{"override": map[string]any{
			"statefulSet": map[string]any{"spec": map[string]any{"replicas": active.copies}},
		}}})
		refuses(ctx, "spec.override.statefulSet.spec.replicas is set", nil)
	})

	if active.copies > 1 {
		It("stays as it is when asked to scale down to 1 instead of 0", func(ctx SpecContext) {
			why("Running only some of the copies isn't safe for this service")
			refuses(ctx, fmt.Sprintf("the operator can't scale a cluster from %d to 1 replicas", active.copies),
				map[string]any{downscaleReplicas: "1"})
		})
	}

	It("is still healthy after the scale downs it refused", func(ctx SpecContext) {
		why("Refusing must not break anything")
		waitFor(ctx, readyTimeout, rabbit.health())
	})

	rabbit.staysUpWhileExcluded()
})

var _ = Describe("Elasticsearch "+active.title, Ordered, func() {
	elastic := elasticsearch()

	elastic.scales()
	elastic.refusesDownTo1()
	elastic.staysUpWhileExcluded()

	// Only with one node, since the operator restarts nodes one by one.
	if active.copies == 1 {
		const label = "e2e-changed"

		elastic.picksUpChanges([]string{elasticStatefulSet},
			func(ctx context.Context) error {
				obj, err := getCR(ctx, elasticsearchGVK, "search")
				if err != nil {
					return err
				}

				patch := fmt.Sprintf(`[{"op":"add","path":"/spec/nodeSets/0/podTemplate/metadata","value":{"labels":{%q:%q}}}]`, label, marker)

				return k8s.client.Patch(ctx, obj, ctrlclient.RawPatch(types.JSONPatchType, []byte(patch)))
			},
			stsPodsHave(elasticStatefulSet, "the label "+label, func(pod corev1.PodTemplateSpec) bool {
				return pod.Labels[label] == marker
			}))
	}
})

var _ = Describe("Redis "+active.title, Ordered, func() {
	const memory = "80Mi"

	servers := []target{{redisGVK, "redis-standalone"}}
	for _, name := range redisReplications() {
		servers = append(servers, target{redisReplicationGVK, name})
	}

	changed := []check{}

	for _, server := range servers {
		changed = append(changed, stsPodsHave(server.name, "a memory request of "+memory, func(pod corev1.PodTemplateSpec) bool {
			return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
				return c.Resources.Requests.Memory().String() == memory
			})
		}))
	}

	redis := redis()

	redis.scales()
	redis.refusesDownTo1()
	redis.staysUpWhileExcluded()

	// The operator can finish work it started before it saw the annotation, and
	// write the old replicas back once. That is too rare to wait for, so the
	// test writes them itself.
	It("is scaled down again if its pods come back during downtime", func(ctx SpecContext) {
		why("We've seen the Redis operator bring them back once")
		redis.annotate(ctx, map[string]any{forceDowntime: "true"})
		waitFor(ctx, scaleTimeout, redis.down()...)
		settles(ctx, redis.down()...)

		for _, name := range redisStatefulSets() {
			replicas := shared.Replicas[name]

			By(fmt.Sprintf("StatefulSet %s: set spec.replicas=%d", name, replicas))
			Expect(patchCR(ctx, statefulSetGVK, name, map[string]any{"spec": map[string]any{"replicas": replicas}})).To(Succeed())
		}

		settles(ctx, redis.down()...)

		redis.annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, redis.up()...)
		redis.waitHealthyWithData(ctx)
		redis.annotate(ctx, map[string]any{forceUptime: nil})
	})

	redis.picksUpChanges(redisStatefulSets(),
		func(ctx context.Context) error {
			for _, server := range servers {
				if err := patchCR(ctx, server.gvk, server.name, map[string]any{"spec": map[string]any{
					"kubernetesConfig": map[string]any{"resources": map[string]any{"requests": map[string]any{"memory": memory}}},
				}}); err != nil {
					return err
				}
			}

			return nil
		}, changed...)
})

var _ = Describe("Postgres "+active.title, Ordered, func() { postgres().scales() })

var _ = Describe("MongoDB "+active.title, Ordered, func() { mongodb().scales() })
