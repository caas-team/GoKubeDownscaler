//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Ginkgo runs the setup once, then tests each kind of service
// (services_test.go) and each way to install the downscaler
// (installations_test.go) at the same time, then the whole namespace on its own
// (namespace_test.go). It always cleans up at the end, also after Ctrl-C.
func TestE2E(t *testing.T) {
	if errProfile != nil {
		t.Fatal(errProfile)
	}

	output = GinkgoWriter

	if GinkgoParallelProcess() == 1 {
		go answerCtrlC()
	}

	RegisterFailHandler(Fail)
	RunSpecs(t, "Downscaler end-to-end, profile "+active.name)
}

// answerCtrlC says what happens after a Ctrl-C. Ginkgo says it too, but above a
// long progress report from every process, and it holds back what we print. So
// this goes straight to the terminal, a moment later. CI has no terminal.
func answerCtrlC() {
	pressed := make(chan os.Signal, 2)
	signal.Notify(pressed, os.Interrupt)

	terminal, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	if err != nil {
		return
	}

	<-pressed
	time.Sleep(time.Second)
	fmt.Fprint(terminal, "\n\nCtrl-C received. Stopping the tests, then cleaning up. This can take a few minutes.\n"+
		"Don't press it again, or the cleanup is cut short.\n\n")

	<-pressed
	fmt.Fprint(terminal, "\n\nCtrl-C received again, so the cleanup is cut short. To remove what is left, run: make clean-e2e\n\n")
}

// sharedState is what the setup passes on to every process Ginkgo runs tests in.
type sharedState struct {
	Context     string            // the cluster the setup used, in case someone switches meanwhile
	Marker      string            // the test data written into every service
	Replicas    map[string]int64  // of each StatefulSet the downscaler scales
	Generations map[string]int64  // of each Deployment
	Restarts    map[string]int32  // of each downscaler pod
	Tags        map[string]string // of each image the setup built
}

var shared sharedState

var _ = SynchronizedBeforeSuite(func(ctx SpecContext) []byte {
	connectToCluster("")

	stop := showPodChanges()
	defer stop()

	for _, s := range setupSteps(ctx) {
		By("setup: " + s.name)
		Expect(s.run()).To(Succeed())
	}

	// Scaling a broken service would only give misleading results.
	waitFor(ctx, readyTimeout,
		single(check{"the downscaler is ready", downscalerReady}),
		single(check{"all pods in " + testNamespace + " are ready", podsReady}))
	waitFor(ctx, readyTimeout, everythingHealthy()...)
	showNodes(ctx, allTargets()...)

	shared = sharedState{
		Context:     k8s.context,
		Marker:      marker,
		Replicas:    map[string]int64{},
		Generations: map[string]int64{},
		Tags:        shared.Tags,
	}

	writeTestData(ctx)

	recordReplicas(ctx)

	for _, name := range []string{"web", "web-excluded"} {
		shared.Generations[name] = getDeployment(ctx, name).Generation
	}

	restarts, err := downscalerRestarts(ctx)
	Expect(err).NotTo(HaveOccurred())

	shared.Restarts = restarts

	data, err := json.Marshal(shared)
	Expect(err).NotTo(HaveOccurred())

	return data
}, func(data []byte) {
	Expect(json.Unmarshal(data, &shared)).To(Succeed())
	connectToCluster(shared.Context)

	marker = shared.Marker
}, NodeTimeout(45*time.Minute))

// recordReplicas remembers how many replicas each StatefulSet has while it is up.
func recordReplicas(ctx context.Context) {
	GinkgoHelper()

	list, err := k8s.kube.AppsV1().StatefulSets(testNamespace).List(ctx, metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())

	for i := range list.Items {
		shared.Replicas[list.Items[i].Name] = int64(*list.Items[i].Spec.Replicas)
	}
}

// The cleanup limits its own waits. Without a limit here too, Ginkgo would stop
// it 30 seconds after a Ctrl-C.
var _ = SynchronizedAfterSuite(func() {}, func(ctx SpecContext) {
	if k8s == nil {
		return // it never connected to a cluster it may use
	}

	saveDownscalerLog(ctx)

	// Shows the cleanup as it happens. With one process, Ginkgo already does.
	if suite, _ := GinkgoConfiguration(); suite.ParallelTotal > 1 {
		GinkgoWriter.TeeTo(os.Stdout)
		defer GinkgoWriter.ClearTeeWriters()
	}

	if os.Getenv("E2E_SKIP_SETUP") != "1" {
		By("cleanup: remove the downscaler, the services and their storage")

		stop := showPodChanges()
		defer stop()

		progress("cleaning up, please wait")
		Expect(cleanUpAfterRun()).To(Succeed())
		progress("cleanup finished")
	}
}, NodeTimeout(3*removeTimeout))

// A failed test shows the last thing the downscaler did.
var _ = AfterEach(func(ctx SpecContext) {
	if !CurrentSpecReport().Failed() {
		return
	}

	pods, err := downscalerPods(ctx)
	if err != nil {
		return
	}

	for i := range pods {
		AddReportEntry("the end of the log of "+pods[i].Name,
			podLogTail(ctx, pods[i].Name, &corev1.PodLogOptions{}), ReportEntryVisibilityFailureOrVerbose)
	}
})

func connectToCluster(name string) {
	GinkgoHelper()

	if k8s != nil {
		return
	}

	connected, err := connect(name)
	Expect(err).NotTo(HaveOccurred())

	k8s = connected
}

// saveDownscalerLog keeps the downscaler's whole log next to Ginkgo's report,
// since the cleanup removes its pod.
func saveDownscalerLog(ctx context.Context) {
	folder := os.Getenv("E2E_RESULTS")

	if folder == "" {
		return
	}

	logs, err := downscalerLogs(ctx)
	if err == nil {
		err = os.WriteFile(filepath.Join(folder, "downscaler.log"), []byte(logs), 0o600)
	}

	if err != nil {
		progress("could not save the downscaler's log: %v", err)
	}
}

// why prints the reason a test exists as its first step.
func why(reason string) {
	GinkgoHelper()
	By("Why: " + reason)
}

// checkGroup is a set of checks that the output shows as one line.
type checkGroup struct {
	name   string
	checks []check
}

func single(c check) checkGroup {
	return checkGroup{name: c.name, checks: []check{c}}
}

// singles shows each check on its own line.
func singles(checks ...check) []checkGroup {
	groups := make([]checkGroup, 0, len(checks))
	for _, c := range checks {
		groups = append(groups, single(c))
	}

	return groups
}

// waitFor waits for each check to hold, one after the other. A failure or a
// progress report names the check it is waiting for.
func waitFor(ctx context.Context, timeout time.Duration, groups ...checkGroup) {
	GinkgoHelper()

	for _, group := range groups {
		By("wait: " + group.name)

		for _, c := range group.checks {
			Eventually(ctx, holds(c)).WithTimeout(timeout).WithPolling(checkInterval).Should(Succeed())
		}
	}
}

// staysTrue checks that every check keeps holding for three scans.
func staysTrue(ctx context.Context, groups ...checkGroup) {
	GinkgoHelper()

	for _, group := range groups {
		By("stays true: " + group.name)
	}

	Consistently(ctx, allHold(groups)).WithTimeout(3 * scanInterval).WithPolling(checkInterval).Should(Succeed())
}

// settleTimeout is how long an operator gets to finish work it started before
// the downscaler told it to leave a service alone. That can undo the scaling once,
// and Kubernetes can take 30 seconds to stop a pod that has only just started.
const settleTimeout = time.Minute

// settles waits until every check has held for three scans in a row.
func settles(ctx context.Context, groups ...checkGroup) {
	GinkgoHelper()

	settlesWithin(ctx, settleTimeout, groups...)
}

func settlesWithin(ctx context.Context, timeout time.Duration, groups ...checkGroup) {
	GinkgoHelper()

	for _, group := range groups {
		By("settles: " + group.name)
	}

	Eventually(ctx, allHold(groups)).WithTimeout(timeout).WithPolling(checkInterval).
		MustPassRepeatedly(int(3 * scanInterval / checkInterval)).Should(Succeed())
}

func allHold(groups []checkGroup) func(Gomega, context.Context) {
	return func(g Gomega, ctx context.Context) {
		for _, group := range groups {
			for _, c := range group.checks {
				holds(c)(g, ctx)
			}
		}
	}
}

func holds(c check) func(Gomega, context.Context) {
	return func(g Gomega, ctx context.Context) {
		ok, seen := c.ok(ctx)
		g.Expect(ok).To(BeTrueBecause("%s, but saw: %s", c.name, seen))
	}
}
