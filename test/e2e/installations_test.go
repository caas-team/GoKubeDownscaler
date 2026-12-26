//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests cover the ways people install the downscaler. Each has its own
// namespace and downscaler, so they run at the same time as the service tests.

const secondNamespaceFile = "second-namespace.yaml"

var deploymentGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}

// needsOwnInstallation skips tests that change how the downscaler is installed
// when the run has to use the one that is there.
func needsOwnInstallation() {
	GinkgoHelper()

	if os.Getenv("E2E_SKIP_SETUP") == "1" {
		Skip("it needs its own installation of the downscaler, and E2E_SKIP_SETUP=1 uses yours")
	}
}

// install changes how the downscaler is installed.
func install(ctx context.Context, want *installation) {
	GinkgoHelper()
	By("install the downscaler for these tests")
	Expect(installDownscaler(ctx, want)).To(Succeed())
}

// wake brings every service back, whatever the test before this one left behind.
func wake(ctx context.Context) {
	GinkgoHelper()
	annotateNamespace(ctx, map[string]any{forceDowntime: nil, downtime: nil, forceUptime: "true"})
	waitFor(ctx, scaleTimeout, single(check{"no " + originalReplicas + " annotations are left", noOriginalAnnotations}))
	waitFor(ctx, readyTimeout, everythingHealthy()...)
	annotateNamespace(ctx, map[string]any{forceUptime: nil})
}

// running is every service healthy with all its pods, and not marked as scaled down.
func running(services ...service) []checkGroup {
	groups := make([]checkGroup, 0, 2*len(services))

	for _, s := range services {
		for _, t := range s.targets {
			groups = append(groups, single(crAnnotation(t.gvk, t.name, originalReplicas, "")))
		}

		groups = append(groups, s.health())
	}

	return groups
}

// holdNow expects every check to hold already, without waiting.
func holdNow(ctx context.Context, groups ...checkGroup) {
	GinkgoHelper()

	for _, group := range groups {
		By("already: " + group.name)

		for _, c := range group.checks {
			ok, seen := c.ok(ctx)
			Expect(ok).To(BeTrueBecause("%s, but saw: %s", c.name, seen))
		}
	}
}

var _ = inOwnNamespace("An upgrade that adds the operators' services", "upgrade", allServices, func() {
	var before map[string]any

	inSecond := func(want int32) check {
		return check{
			name: fmt.Sprintf("Deployment web-second in %s has %d replicas", secondNamespace, want),
			ok: func(ctx context.Context) (bool, string) {
				deploy, err := k8s.kube.AppsV1().Deployments(secondNamespace).Get(ctx, "web-second", metav1.GetOptions{})
				if err != nil {
					return false, err.Error()
				}

				return *deploy.Spec.Replicas == want, itoa(int64(*deploy.Spec.Replicas))
			},
		}
	}

	annotateSecond := func(ctx context.Context, annotations map[string]any) {
		GinkgoHelper()
		By("namespace " + secondNamespace + ": " + describeAnnotations(annotations))

		patch, err := mergeAnnotations(annotations)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8s.client.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: secondNamespace}}, patch)).To(Succeed())
	}

	BeforeAll(func(ctx SpecContext) {
		before = settingsOf(ctx)

		DeferCleanup(func(ctx SpecContext) { Expect(removeSecondNamespace(ctx)).To(Succeed()) }, NodeTimeout(removeTimeout))
		Expect(createSecondNamespace(ctx)).To(Succeed())

		install(ctx, &installation{resources: []string{"deployments", "statefulsets"}})
	})

	AfterAll(func(ctx SpecContext) { expectNoDownscalerRestarts(ctx) })

	It("leaves the operators' StatefulSets alone until their services are included", func(ctx SpecContext) {
		why("Scaling them directly would only fight with the operator")
		annotateNamespace(ctx, map[string]any{forceDowntime: "true"})
		waitFor(ctx, scaleTimeout, single(deploymentAt("web", 0)))
		staysTrue(ctx, running(services()...)...)
	})

	// This is also the normal way to install it: for every namespace.
	It("scales them down once they are included, in the middle of downtime", func(ctx SpecContext) {
		why("An upgrade doesn't wait for the morning")
		install(ctx, &installation{everyNamespace: true})
		Expect(checkDownscalerAccess(ctx)).To(Succeed())
		waitFor(ctx, scaleTimeout, everythingDown()...)
		waitFor(ctx, scaleTimeout, single(podsGone(allTargets()...)))
	})

	It("doesn't let a typo in one namespace stop the others", func(ctx SpecContext) {
		why("One team's typo once stopped the downscaler for everyone")

		waitFor(ctx, scaleTimeout, single(logged("failed to get namespace annotations")))
		staysTrue(ctx, single(inSecond(1)))
	})

	It("scales the namespace with the typo once that is fixed", func(ctx SpecContext) {
		why("Fixing it should be enough, without restarting anything")
		annotateSecond(ctx, map[string]any{downtime: nil, forceDowntime: "true"})
		waitFor(ctx, scaleTimeout, single(inSecond(0)))
		annotateSecond(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, single(inSecond(1)))
	})

	It("brings everything back healthy, with its data", func(ctx SpecContext) {
		why("It has to work in the morning after the upgrade too")
		annotateNamespace(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
		waitFor(ctx, scaleTimeout, everythingUp()...)
		waitFor(ctx, readyTimeout, everythingHealthy()...)
		waitFor(ctx, dataTimeout, dataOf("")...)
		annotateNamespace(ctx, map[string]any{forceUptime: nil})
	})

	It("changed no other setting of any service", func(ctx SpecContext) {
		why("The downscaler once dropped settings it didn't know when it saved")

		after := settingsOf(ctx)

		for name, settings := range before {
			By(name + " has the same settings")
			Expect(after[name]).To(Equal(settings))
		}
	})
})

var _ = inOwnNamespace("A default uptime in another time zone", "schedule", []func() service{redis}, func() {
	BeforeAll(func(ctx SpecContext) {
		// Read as UTC, this uptime would be nine hours away.
		tokyo, err := time.LoadLocation("Asia/Tokyo")
		Expect(err).NotTo(HaveOccurred())

		// Leave time to install the downscaler and to scale everything down.
		start := time.Now().In(tokyo).Add(150 * time.Second)
		uptime := fmt.Sprintf("Mon-Sun %s-%s", start.Format("15:04"), start.Add(2*time.Hour).Format("15:04"))

		By("DEFAULT_UPTIME=" + uptime + ", DEFAULT_TIMEZONE=Asia/Tokyo")
		install(ctx, &installation{env: map[string]string{"DEFAULT_UPTIME": uptime, "DEFAULT_TIMEZONE": "Asia/Tokyo"}})
	})

	AfterAll(func(ctx SpecContext) { expectNoDownscalerRestarts(ctx) })

	It("scales everything down before the uptime starts", func(ctx SpecContext) {
		why("Most people set one schedule for everything")
		waitFor(ctx, scaleTimeout, everythingDown()...)
	})

	It("brings everything back when the uptime starts", func(ctx SpecContext) {
		why("Nobody should have to do anything in the morning")
		waitFor(ctx, scaleTimeout, everythingUp()...)
		waitFor(ctx, readyTimeout, everythingHealthy()...)
		waitFor(ctx, dataTimeout, dataOf("")...)
	})
})

// Only these can't run with some of their pods. RabbitMQ can't either, but that
// takes more than one pod to see, so the HA setup tests it (services_test.go).
var _ = inOwnNamespace("Services that can't run partly", "partly", []func() service{elasticsearch, redis}, func() {
	Context("when the default is to keep 1 replica", func() {
		BeforeAll(func(ctx SpecContext) {
			By("Deployment web: set spec.replicas=2")
			Expect(patchCR(ctx, deploymentGVK, "web", map[string]any{"spec": map[string]any{"replicas": 2}})).To(Succeed())
			install(ctx, &installation{arguments: []string{"--downtime-replicas=1"}})
		})

		AfterAll(func(ctx SpecContext) {
			expectNoDownscalerRestarts(ctx)
			wake(ctx)
		})

		It("scales down what can run with 1, and leaves the rest running", func(ctx SpecContext) {
			why("Some teams set this for the whole cluster")
			annotateNamespace(ctx, map[string]any{forceDowntime: "true"})
			waitFor(ctx, scaleTimeout, single(deploymentAt("web", 1)))

			for _, t := range allTargets() {
				waitFor(ctx, scaleTimeout, single(logged(fmt.Sprintf(
					"refusing to scale down %s %s/%s: it can only be scaled down to 0 replicas, not to 1", t.gvk.Kind, testNamespace, t.name))))
			}

			staysTrue(ctx, append(running(services()...), single(deploymentAt("web", 1)))...)
		})
	})

	// With --once the downscaler scans one time and exits, for people who run it
	// from a CronJob. Nothing scans again, so it has to finish everything first.
	Context("when the downscaler only scans once", func() {
		elastic := elasticsearch()
		web := service{targets: []target{{deploymentGVK, "web"}}}

		annotate := func(ctx context.Context, annotations map[string]any) {
			GinkgoHelper()
			elastic.annotate(ctx, annotations)
			web.annotate(ctx, annotations)
		}

		BeforeAll(func(ctx SpecContext) {
			install(ctx, &installation{replicas: "0"})
			waitFor(ctx, readyTimeout, elastic.health(), single(deploymentReady("web")))
			DeferCleanup(func(ctx SpecContext) { annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: nil}) })
		})

		It("has scaled everything down when it exits", func(ctx SpecContext) {
			why("It once exited before it had scaled every StatefulSet")
			annotate(ctx, map[string]any{forceDowntime: "true"})
			scanOnce(ctx)
			holdNow(ctx, append(elastic.down(), single(deploymentAt("web", 0)))...)
			waitFor(ctx, scaleTimeout, single(podsGone(elastic.targets...)))
		})

		It("has scaled everything back up when it exits", func(ctx SpecContext) {
			why("The next scan may be hours away")
			annotate(ctx, map[string]any{forceDowntime: nil, forceUptime: "true"})
			scanOnce(ctx)
			holdNow(ctx, append(elastic.up(), single(deploymentAt("web", 2)))...)
			elastic.waitHealthyWithData(ctx)
		})
	})
})

// The webhook runs without the downscaler here, so everything these tests see
// is the webhook's work. They send each service to Kubernetes as a dry run: that
// goes through the webhook and the operators' own checks, but starts nothing.
var _ = inOwnNamespace("The webhook", "webhook", nil, func() {
	BeforeAll(func(ctx SpecContext) {
		install(ctx, &installation{replicas: "0", webhook: true})

		// Kubernetes needs a moment to trust the webhook's new certificate, and
		// goes on without the webhook until then.
		Eventually(ctx, func(g Gomega, ctx context.Context) {
			g.Expect(scaledDown(dryRunCreate(ctx, g, newServices(g)[0], map[string]string{forceDowntime: "true"}))).To(BeTrue())
		}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Succeed())
	})

	It("creates every kind of service scaled down during downtime", func(ctx SpecContext) {
		why("Otherwise they would run until the next scan")

		for _, object := range newServices(Default) {
			if object.GetKind() == mongoDBCommunityGVK.Kind {
				continue
			}

			By(object.GetKind() + " " + object.GetName())
			Expect(scaledDown(dryRunCreate(ctx, Default, object, map[string]string{forceDowntime: "true"}))).To(BeTrue())
		}
	})

	It("creates a new MongoDB as it is, even during downtime", func(ctx SpecContext) {
		why("Its operator can't bring back one that has never run")

		for _, object := range newServices(Default) {
			if object.GetKind() == mongoDBCommunityGVK.Kind {
				Expect(scaledDown(dryRunCreate(ctx, Default, object, map[string]string{forceDowntime: "true"}))).To(BeFalse())
			}
		}
	})

	It("changes nothing outside downtime, or when a service is excluded", func(ctx SpecContext) {
		why("It sees every service anyone creates")

		for _, object := range newServices(Default) {
			By(object.GetKind() + " " + object.GetName())
			Expect(scaledDown(dryRunCreate(ctx, Default, object, nil))).To(BeFalse())
			Expect(scaledDown(dryRunCreate(ctx, Default, object, map[string]string{forceDowntime: "true", exclude: "true"}))).To(BeFalse())
		}
	})

	It("creates a service as it is when it can't run with 1 replica", func(ctx SpecContext) {
		why("It must refuse the same things as the downscaler")

		for _, object := range newServices(Default) {
			if kind := object.GetKind(); kind != "Elasticsearch" && !strings.HasPrefix(kind, "Redis") {
				continue
			}

			By(object.GetKind() + " " + object.GetName())
			Expect(scaledDown(dryRunCreate(ctx, Default, object,
				map[string]string{forceDowntime: "true", downscaleReplicas: "1"}))).To(BeFalse())
		}
	})
})

// settingsOf is the spec and the labels of every service and of the web Deployment.
func settingsOf(ctx context.Context) map[string]any {
	GinkgoHelper()

	settings := map[string]any{}

	for _, t := range append(allTargets(), target{deploymentGVK, "web"}) {
		obj, err := getCR(ctx, t.gvk, t.name)
		Expect(err).NotTo(HaveOccurred())

		settings[t.String()] = map[string]any{"spec": obj.Object["spec"], "labels": obj.GetLabels()}
	}

	return settings
}

// createSecondNamespace never takes over a namespace someone else made.
func createSecondNamespace(ctx context.Context) error {
	existed, err := namespaceExists(ctx, secondNamespace)
	if err != nil {
		return err
	}

	ours, err := createdBySuite(ctx, secondNamespace)
	if err != nil {
		return err
	}

	if existed && !ours {
		return fmt.Errorf("namespace %s %w", secondNamespace, errNotSuites)
	}

	// One that an earlier run left can have other annotations.
	if err := removeSecondNamespace(ctx); err != nil {
		return err
	}

	return applyFile(ctx, testdata(secondNamespaceFile), "")
}

func removeSecondNamespace(ctx context.Context) error {
	ours, err := createdBySuite(ctx, secondNamespace)
	if err != nil || !ours {
		return err
	}

	err = k8s.kube.CoreV1().Namespaces().Delete(ctx, secondNamespace, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove the %s namespace: %w", secondNamespace, err)
	}

	return waitForNamespaceGone(ctx, secondNamespace)
}

// newServices is every service in the profile's file, under a new name.
func newServices(gomega Gomega) []*unstructured.Unstructured {
	objects, err := readObjects(active.namespaceFile)
	gomega.Expect(err).NotTo(HaveOccurred())

	objects = slices.DeleteFunc(objects, func(object *unstructured.Unstructured) bool {
		return object.GetKind() == "Secret" || object.GetAnnotations()[exclude] != ""
	})
	// Every kind the downscaler scales here, except StatefulSets: only operators make those.
	gomega.Expect(objects).To(HaveLen(len(resources) - 1))

	for _, object := range objects {
		object.SetName("new-" + object.GetName())
		object.SetNamespace(testNamespace)
	}

	return objects
}

// dryRunCreate is what Kubernetes would have created.
func dryRunCreate(
	ctx context.Context, gomega Gomega, object *unstructured.Unstructured, annotations map[string]string,
) *unstructured.Unstructured {
	created := object.DeepCopy()

	all := created.GetAnnotations()
	if all == nil {
		all = map[string]string{}
	}

	for key, value := range annotations {
		all[key] = value
	}

	created.SetAnnotations(all)
	gomega.Expect(k8s.client.Create(ctx, created, ctrlclient.DryRunAll)).To(Succeed())

	return created
}

// scaledDown says whether a service is marked as scaled down and won't start any pods.
func scaledDown(object *unstructured.Unstructured) bool {
	annotations := object.GetAnnotations()
	if annotations[originalReplicas] == "" {
		return false
	}

	for _, key := range []string{eckPause, redisSkip, redisReplicationSkip, redisSentinelSkip} {
		if annotations[key] == "true" {
			return true
		}
	}

	for _, field := range []string{"replicas", "members"} {
		if value, found, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", field); found && fmt.Sprint(value) == "0" {
			return true
		}
	}

	return annotations[cnpgHibernation] == "on"
}

var errScanFailed = errors.New("the downscaler failed")

// scanOnce runs the downscaler with --once, in a pod like those of its own
// Deployment, and waits until it exits.
func scanOnce(ctx context.Context) {
	GinkgoHelper()
	By("run the downscaler with --once")

	deploy, err := k8s.kube.AppsV1().Deployments(downscalerNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	// Without the Deployment's labels, or that would delete the pod as one too many.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "downscaler-once-"},
		Spec:       *deploy.Spec.Template.Spec.DeepCopy(),
	}
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever

	container := &pod.Spec.Containers[0]
	container.Args = append(container.Args, "--once")
	container.ReadinessProbe, container.LivenessProbe, container.StartupProbe = nil, nil, nil

	pods := k8s.kube.CoreV1().Pods(downscalerNamespace)

	pod, err = pods.Create(ctx, pod, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(pods.Delete, pod.Name, metav1.DeleteOptions{})

	Eventually(ctx, func(ctx context.Context) (corev1.PodPhase, error) {
		now, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return "", err
		}

		if now.Status.Phase == corev1.PodFailed {
			return "", StopTrying("it exited with an error").Wrap(fmt.Errorf("%w:\n%s", errScanFailed,
				podLogTail(ctx, pod.Name, &corev1.PodLogOptions{})))
		}

		return now.Status.Phase, nil
	}).WithTimeout(scaleTimeout).WithPolling(checkInterval).Should(Equal(corev1.PodSucceeded))
}
