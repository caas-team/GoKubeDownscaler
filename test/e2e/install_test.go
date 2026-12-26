//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// helmRepositories are the chart repositories the setup installs from.
var helmRepositories = map[string]string{
	"jetstack": "https://charts.jetstack.io",
	"elastic":  "https://helm.elastic.co",
	"ot-helm":  "https://ot-container-kit.github.io/helm-charts",
	"cnpg":     "https://cloudnative-pg.github.io/charts",
	"mongodb":  "https://mongodb.github.io/helm-charts",
}

// refreshedRepos are the repositories whose chart list is up to date in this run.
var refreshedRepos = map[string]bool{}

// helmRepos adds the repositories that are missing or point somewhere else.
// It doesn't refresh the others: helmInstall does that only when it has
// something to install.
func helmRepos() error {
	known := map[string]string{}

	// helm repo list fails when there are no repositories at all.
	if out, err := exec.Command("helm", "repo", "list", "-o", "json").Output(); err == nil {
		var repos []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		if err := json.Unmarshal(out, &repos); err != nil {
			return fmt.Errorf("read the helm repositories: %w", err)
		}

		for _, repo := range repos {
			known[repo.Name] = repo.URL
		}
	}

	for _, name := range sortedKeys(helmRepositories) {
		url := helmRepositories[name]
		if known[name] == url {
			continue
		}

		if err := helm("repo", "add", name, url, "--force-update"); err != nil {
			return err
		}

		refreshedRepos[name] = true // adding a repository downloads its chart list
	}

	progress("helm repositories in place")

	return nil
}

// helmInstall installs or upgrades a chart, but only when the cluster doesn't
// already have it at this version with exactly these settings ("key=value").
func helmInstall(name, chart, version, namespace string, settings ...string) error {
	reason, err := helmChangeNeeded(name, chart, version, namespace, settings)
	if err != nil {
		return err
	}

	if reason == "" {
		progress("%s is already installed at %s with these settings", name, version)
		return nil
	}

	progress("%s %s", name, reason)

	repo, _, _ := strings.Cut(chart, "/")
	if !refreshedRepos[repo] {
		if err := helm("repo", "update", repo); err != nil {
			return err
		}

		refreshedRepos[repo] = true
	}

	args := []string{"upgrade", "--install", name, chart, "--version", version, "-n", namespace, "--create-namespace", "--wait"}
	for _, setting := range settings {
		args = append(args, "--set", setting)
	}

	return helm(args...)
}

// helmRelease is a release as helm list shows it.
type helmRelease struct {
	Status string `json:"status"`
	Chart  string `json:"chart"`
}

// helmReleases lists the releases in a namespace whose name matches the filter.
func helmReleases(namespace, filter string) ([]helmRelease, error) {
	// Helm 4 has no --all; these are every status but the old revisions.
	out, err := helmOutput("list", "-n", namespace, "--filter", filter,
		"--deployed", "--failed", "--pending", "--uninstalling", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the releases in %s: %w", namespace, err)
	}

	var releases []helmRelease
	if err := json.Unmarshal(out, &releases); err != nil {
		return nil, fmt.Errorf("read the releases in %s: %w", namespace, err)
	}

	return releases, nil
}

// helmChangeNeeded says why the release needs installing or upgrading, or
// returns "" when it is already deployed at this version with these settings.
func helmChangeNeeded(name, chart, version, namespace string, settings []string) (string, error) {
	releases, err := helmReleases(namespace, "^"+name+"$")
	if err != nil {
		return "", err
	}

	if len(releases) == 0 {
		return "is not installed; installing " + version, nil
	}

	installed := releases[0]
	if installed.Status != "deployed" {
		return fmt.Sprintf("last install is %q; installing %s again", installed.Status, version), nil
	}

	if want := path.Base(chart) + "-" + version; installed.Chart != want {
		return fmt.Sprintf("is %s; upgrading to %s", installed.Chart, want), nil
	}

	out, err := helmOutput("get", "values", name, "-n", namespace, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("read the %s settings: %w", name, err)
	}

	var values map[string]any
	if err := json.Unmarshal(out, &values); err != nil {
		return "", fmt.Errorf("read the %s settings: %w", name, err)
	}

	have := map[string]string{}
	flattenValues("", values, have)

	want := map[string]string{}

	for _, setting := range settings {
		key, value, _ := strings.Cut(setting, "=")
		want[key] = value
	}

	if !maps.Equal(have, want) {
		return fmt.Sprintf("settings changed (installed: %s); upgrading", formatSettings(have)), nil
	}

	return "", nil
}

// helmOutput runs a read-only helm command against the test cluster and returns
// its output, with helm's own message in the error when it fails.
func helmOutput(args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	//nolint:gosec // the arguments are the setup's own release names
	cmd := exec.Command("helm", append([]string{"--kube-context", k8s.context}, args...)...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("helm %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// installRabbitMQOperator applies the RabbitMQ operator release unless the
// operator is already running that version.
func installRabbitMQOperator(ctx context.Context) error {
	want := strings.TrimPrefix(rabbitmqVersion, "v")

	deploy, err := k8s.kube.AppsV1().Deployments("rabbitmq-system").Get(ctx, "rabbitmq-cluster-operator", metav1.GetOptions{})

	switch {
	case apierrors.IsNotFound(err):
		progress("RabbitMQ operator is not installed; installing %s", rabbitmqVersion)
	case err != nil:
		return fmt.Errorf("look up the RabbitMQ operator: %w", err)
	default:
		image := deploy.Spec.Template.Spec.Containers[0].Image
		if strings.HasSuffix(image, ":"+want) {
			progress("RabbitMQ operator is already installed at %s", rabbitmqVersion)
			return nil
		}

		progress("RabbitMQ operator runs %s; installing %s", image, rabbitmqVersion)
	}

	return applyURL(ctx,
		"https://github.com/rabbitmq/cluster-operator/releases/download/"+rabbitmqVersion+"/cluster-operator.yml")
}

// flattenValues turns nested chart values into "a.b.c" keys, the form --set uses.
func flattenValues(prefix string, values map[string]any, into map[string]string) {
	for key, value := range values {
		if nested, ok := value.(map[string]any); ok {
			flattenValues(prefix+key+".", nested, into)
			continue
		}

		into[prefix+key] = fmt.Sprint(value)
	}
}

func formatSettings(settings map[string]string) string {
	if len(settings) == 0 {
		return "none"
	}

	parts := make([]string, 0, len(settings))
	for _, key := range sortedKeys(settings) {
		parts = append(parts, key+"="+settings[key])
	}

	return strings.Join(parts, ", ")
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}
