//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A profile is one shape of the test namespace. The tests are the same for both;
// only the number of pods of each service changes. Services behave differently
// with several copies (leader election, quorum, replicas catching up), so a
// downscale is tested both ways.
//
//	E2E_PROFILE=single  exactly one pod of each service (default)
//	E2E_PROFILE=ha      three pods of each service, each on its own node
type profile struct {
	name          string
	title         string // in the name of every test, to show which setup it runs on
	namespaceFile string // in testdata
	copies        int64  // pods of each service, and nodes needed to keep them apart
}

var profiles = map[string]profile{
	"single": {name: "single", title: "(single)", namespaceFile: "namespace.yaml", copies: 1},
	"ha":     {name: "ha", title: "(HA)", namespaceFile: "namespace-ha.yaml", copies: 3},
}

// active is the profile this run uses, from E2E_PROFILE. It is set before
// anything else, since the tests' names depend on it.
var active, errProfile = selectProfile()

// profileLabel on the test namespace records which profile it was set up
// with: a test namespace cannot be switched in place, because some operators
// (RabbitMQ among them) refuse to scale a cluster down to fewer nodes.
const profileLabel = "e2e.downscaler/profile"

func selectProfile() (profile, error) {
	name := os.Getenv("E2E_PROFILE")
	if name == "" {
		name = "single"
	}

	selected, ok := profiles[name]
	if !ok {
		return profile{}, fmt.Errorf("%w: E2E_PROFILE=%q, use single or ha", errUnsupportedSetting, name)
	}

	return selected, nil
}

// namespaceProfile is the profile the test namespace was set up with, or ""
// when the namespace does not exist or has no label.
func namespaceProfile(ctx context.Context) string {
	ns, err := k8s.kube.CoreV1().Namespaces().Get(ctx, testNamespace, metav1.GetOptions{})
	if err != nil {
		return ""
	}

	return ns.Labels[profileLabel]
}

// prepareNamespace creates the test namespace labeled with the active
// profile, first deleting it if it was set up with another profile.
func prepareNamespace(ctx context.Context) error {
	if err := waitForNamespaceDeletion(ctx); err != nil {
		return err
	}

	if was := namespaceProfile(ctx); was != "" && was != active.name {
		// The namespace stays, with the downscaler's permissions in it; only the
		// services and their storage go, since some operators (RabbitMQ among
		// them) refuse to shrink a cluster in place.
		progress("the test namespace was set up for profile %q; removing its services to set up %q", was, active.name)

		if err := removeServices(ctx, profiles[was].namespaceFile); err != nil {
			return err
		}
	}

	return applyManifests(ctx, fmt.Appendf(nil, "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    %s: %s\n",
		testNamespace, profileLabel, active.name), "")
}

// waitForNamespaceDeletion waits for the test namespace to finish going when
// something has already started deleting it. Applying it meanwhile reports
// "unchanged", and the later steps then fail with "namespace not found".
func waitForNamespaceDeletion(ctx context.Context) error {
	ns, err := k8s.kube.CoreV1().Namespaces().Get(ctx, testNamespace, metav1.GetOptions{})
	if err != nil || ns.DeletionTimestamp == nil {
		return nil //nolint:nilerr // a missing namespace is created by the next step
	}

	progress("the test namespace is being deleted; waiting for that to finish before creating it again")

	return waitForNamespaceGone(ctx, testNamespace)
}

// checkSkippedSetup refuses E2E_SKIP_SETUP=1 when the namespace was set up
// for another profile, since every count the tests expect would be wrong.
func checkSkippedSetup(ctx context.Context) error {
	if was := namespaceProfile(ctx); was != active.name {
		return fmt.Errorf("E2E_SKIP_SETUP=1, but the test namespace was set up for profile %q, not %q: run once without E2E_SKIP_SETUP",
			was, active.name)
	}

	return nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
