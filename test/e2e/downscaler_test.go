//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

var errUnsupportedSetting = errors.New("unsupported setting")

// component is one of the two programs the chart runs.
type component struct {
	image  string
	source string // the folder in both cmd and build
}

var (
	downscalerComponent = component{"gokubedownscaler", "kubedownscaler"}
	webhookComponent    = component{"gokubedownscaler-webhook", "admissioncontroller"}
)

// installation is how the chart is installed. The zero value is how most tests
// run it: one downscaler, limited to the test namespace, without the webhook.
type installation struct {
	resources      []string          // instead of every kind of service
	replicas       string            // instead of 1
	everyNamespace bool              // except the ones that aren't the tests' own, see otherNamespaces
	arguments      []string          // besides the ones the tests always need
	env            map[string]string // for the downscaler
	webhook        bool
	noHealthCheck  bool // Kubernetes doesn't restart a downscaler that hangs
}

// deployDownscaler builds the images with Buildx, as the release workflow does
// unless E2E_IMAGE_BUILD=local, and loads them into the local Docker image
// store, which Docker Desktop's cluster pulls from directly. The images are for
// this machine's own architecture. It then installs the chart from this checkout.
func deployDownscaler(ctx context.Context) error {
	shared.Tags = map[string]string{}

	for _, part := range []component{downscalerComponent, webhookComponent} {
		tag, err := buildImage(part)
		if err != nil {
			return err
		}

		if strings.HasPrefix(k8s.context, "kind-") {
			if err := command("kind", "load", "docker-image", part.image+":"+tag,
				"--name", strings.TrimPrefix(k8s.context, "kind-")); err != nil {
				return err
			}
		}

		shared.Tags[part.image] = tag
	}

	return installDownscaler(ctx, &installation{})
}

// installDownscaler installs the chart, or changes how it is installed, and
// waits until only the downscalers of this installation are left.
func installDownscaler(ctx context.Context, want *installation) error {
	// Never take over a downscaler someone installed themselves.
	owner, err := downscalerRelease()
	if err != nil {
		return err
	}

	if owner == otherRelease {
		return fmt.Errorf("release %s in namespace %s %w; remove it or run with E2E_SKIP_SETUP=1 to test against it",
			release, downscalerNamespace, errNotSuites)
	}

	existed, err := namespaceExists(ctx, downscalerNamespace)
	if err != nil {
		return err
	}

	settings, err := want.settings(ctx)
	if err != nil {
		return err
	}

	args := []string{
		"upgrade", "--install", release, filepath.Join(repoRoot, "deployments", "chart"),
		"-n", downscalerNamespace, "--create-namespace", "--wait", "--timeout=5m",
		// Always start a new pod, even when the image is reused, so the log only
		// holds this run. It also shows that the suite installed the release.
		"--set-string", "podAnnotations." + runAnnotation + "=" + strconv.FormatInt(time.Now().Unix(), 10),
	}
	for _, setting := range settings {
		args = append(args, "--set", setting)
	}

	if err := helm(args...); err != nil {
		return err
	}

	if err := markCreated(ctx, downscalerNamespace, existed); err != nil {
		return err
	}

	return waitForDownscalers(ctx, want)
}

// settings are the chart values of an installation, as "key=value".
func (i *installation) settings(ctx context.Context) ([]string, error) {
	included, replicas := resources, "1"
	if i.resources != nil {
		included = i.resources
	}

	if i.replicas != "" {
		replicas = i.replicas
	}

	// No grace period: the workloads are only minutes old when the tests
	// force downtime, and the default 15 minutes would hold every one back.
	arguments := append([]string{"--interval=" + scanInterval.String(), "--debug", "--json-logs", "--grace-period=0"}, i.arguments...)

	settings := []string{
		"includedResources={" + strings.Join(included, ",") + "}",
		"extraArguments={" + strings.Join(arguments, ",") + "}",
		"image.repository=" + downscalerComponent.image,
		"image.tag=" + shared.Tags[downscalerComponent.image],
		"metrics.enabled=true",
		"replicaCount=" + replicas,
	}

	if i.everyNamespace {
		others, err := otherNamespaces(ctx)
		if err != nil {
			return nil, err
		}

		settings = append(settings, "excludedNamespaces={"+strings.Join(others, ",")+"}")
	} else {
		settings = append(settings, "constrainedNamespaces={"+testNamespace+"}")
	}

	for n, name := range sortedKeys(i.env) {
		settings = append(settings, fmt.Sprintf("extraEnv[%d].name=%s", n, name), fmt.Sprintf("extraEnv[%d].value=%s", n, i.env[name]))
	}

	if i.webhook {
		settings = append(settings,
			"webhookController.enabled=true",
			"webhookController.image.repository="+webhookComponent.image,
			"webhookController.image.tag="+shared.Tags[webhookComponent.image])
	}

	if i.noHealthCheck {
		settings = append(settings, "healthProbes.livenessProbe.enabled=false")
	}

	return settings, nil
}

// otherNamespaces matches every namespace these tests don't use. A
// downscaler that watches the whole cluster gets them as excluded, so that it
// can't scale anything else that runs there.
func otherNamespaces(ctx context.Context) ([]string, error) {
	namespaces, err := k8s.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the namespaces: %w", err)
	}

	// The other tests make theirs at the same time, so those may not exist yet.
	names := []string{mainNamespace}
	for _, name := range ownNamespaces {
		names = append(names, mainNamespace+"-"+name)
	}

	for i := range namespaces.Items {
		names = append(names, namespaces.Items[i].Name)
	}

	slices.Sort(names)

	var others []string

	for _, name := range slices.Compact(names) {
		if name != testNamespace && name != secondNamespace {
			others = append(others, "^"+name+"$")
		}
	}

	return others, nil
}

// waitForDownscalers waits until the pods of an earlier installation are gone.
// Helm only waits for the new ones, and an old one would still scan with its
// own settings.
func waitForDownscalers(ctx context.Context, want *installation) error {
	replicas := 1
	if want.replicas != "" {
		var err error
		if replicas, err = strconv.Atoi(want.replicas); err != nil {
			return fmt.Errorf("replicas %q: %w", want.replicas, err)
		}
	}

	running := 0

	err := wait.PollUntilContextTimeout(ctx, pollInterval, setupWaitTimeout, true, func(ctx context.Context) (bool, error) {
		pods, err := downscalerPods(ctx)
		running = len(pods)

		return running == replicas, err
	})
	if err != nil {
		return fmt.Errorf("%d downscaler pods instead of %d: %w", running, replicas, err)
	}

	return nil
}

// buildImage builds the image of a component: from its release Dockerfile by
// default, or with E2E_IMAGE_BUILD=local from a binary built on this machine.
func buildImage(part component) (string, error) {
	switch mode := os.Getenv("E2E_IMAGE_BUILD"); mode {
	case "":
		tag := fmt.Sprintf("e2e-%d", time.Now().Unix())

		return tag, command("docker", "buildx", "build", "--load", "--progress=plain",
			"-f", filepath.Join(repoRoot, "build", part.source, "Dockerfile"),
			"-t", part.image+":"+tag, repoRoot)
	case "local":
		return buildLocalImage(part)
	default:
		return "", fmt.Errorf("%w: E2E_IMAGE_BUILD=%q, use local or leave it unset", errUnsupportedSetting, mode)
	}
}

// buildLocalImage builds a component for Linux with this machine's Go build
// cache, so a rebuild only compiles what changed, then wraps the binary in an
// image like the release Dockerfile's final stage. The tag comes from the binary,
// so the next run reuses the image when the code hasn't changed.
func buildLocalImage(part component) (string, error) {
	dir, err := os.MkdirTemp("", "gokubedownscaler-e2e-image-")
	if err != nil {
		return "", fmt.Errorf("failed to create the image build folder: %w", err)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w",
		"-o", filepath.Join(dir, "app"), "./cmd/"+part.source)
	build.Dir = repoRoot

	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")

	if err := runCommand(build); err != nil {
		return "", err
	}

	binary, err := os.ReadFile(filepath.Join(dir, "app"))
	if err != nil {
		return "", fmt.Errorf("failed to read the built %s: %w", part.image, err)
	}

	tag := fmt.Sprintf("e2e-%.12x", sha256.Sum256(binary))
	ref := part.image + ":" + tag

	if exec.Command("docker", "image", "inspect", ref).Run() == nil {
		progress("%s hasn't changed; reusing image %s", part.image, ref)
		return tag, nil
	}

	dockerfile := "FROM scratch\nCOPY app /app/app\nENTRYPOINT [\"/app/app\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return "", fmt.Errorf("failed to write the image Dockerfile: %w", err)
	}

	return tag, command("docker", "buildx", "build", "--load", "--progress=plain", "-t", ref, dir)
}
