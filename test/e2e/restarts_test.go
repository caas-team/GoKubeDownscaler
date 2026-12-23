//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The downscaler exits when it hits an error it cannot carry on from, and
// Kubernetes restarts it. A restart in the middle of a run can go unnoticed by
// every other check, since the restarted downscaler picks up where it left off,
// so the run fails if it happened, and shows why.

func downscalerPods(ctx context.Context) ([]corev1.Pod, error) {
	pods, err := k8s.kube.CoreV1().Pods(downscalerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "application=" + deploymentName,
	})
	if err != nil {
		return nil, fmt.Errorf("list downscaler pods: %w", err)
	}

	return pods.Items, nil
}

func restartCount(pod *corev1.Pod) int32 {
	var count int32
	for _, status := range pod.Status.ContainerStatuses {
		count += status.RestartCount
	}

	return count
}

// downscalerRestarts is each downscaler pod's restart count. The setup records
// it, so restarts from before the run (E2E_SKIP_SETUP=1) are not counted.
func downscalerRestarts(ctx context.Context) (map[string]int32, error) {
	pods, err := downscalerPods(ctx)
	if err != nil {
		return nil, err
	}

	restarts := make(map[string]int32, len(pods))
	for i := range pods {
		restarts[pods[i].Name] = restartCount(&pods[i])
	}

	return restarts, nil
}

// expectNoDownscalerRestarts fails if any downscaler pod restarted during the
// run, with the reason it stopped and the last lines it wrote before stopping.
func expectNoDownscalerRestarts(ctx context.Context) {
	GinkgoHelper()

	pods, err := downscalerPods(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(pods).NotTo(BeEmpty(), "found no downscaler pod in %s", downscalerNamespace)

	var restarted []string

	for i := range pods {
		pod := &pods[i]

		extra := restartCount(pod) - shared.Restarts[pod.Name]
		if extra <= 0 {
			continue
		}

		why := fmt.Sprintf("pod %s restarted %d time(s)", pod.Name, extra)

		var whySb77 strings.Builder
		for _, status := range pod.Status.ContainerStatuses {
			if ended := status.LastTerminationState.Terminated; ended != nil {
				whySb77.WriteString(fmt.Sprintf(", last because of %s, exit code %d", ended.Reason, ended.ExitCode))
			}
		}
		why += whySb77.String()

		restarted = append(restarted, why+". Its last lines before that:\n"+podLogTail(ctx, pod.Name, &corev1.PodLogOptions{Previous: true}))
	}

	Expect(restarted).To(BeEmpty())
}

// podLogTail is the last lines a downscaler pod logged, or why they can't be read.
func podLogTail(ctx context.Context, pod string, options *corev1.PodLogOptions) string {
	lines := int64(50)
	options.TailLines = &lines

	raw, err := k8s.kube.CoreV1().Pods(downscalerNamespace).GetLogs(pod, options).DoRaw(ctx)
	if err != nil {
		return "(could not read it: " + err.Error() + ")"
	}

	return string(raw)
}
