//go:build e2e

// Package e2e deploys the downscaler with its Helm chart onto a local cluster,
// next to real operators, and checks downscaling and upscaling end to
// end. Run it from the repository root:
//
//	make test-e2e-single   exactly one pod of each service
//	make test-e2e-ha       three pods of each service, each on its own node
//
// The cluster is the current kubeconfig context, which must be a local one
// (docker-desktop or kind-*). Environment:
//
//	E2E_PROFILE=single|ha     one pod of each service (default), or three;
//	                          see profile_test.go
//	E2E_SKIP_SETUP=1          reuse the operators and services a previous run
//	                          installed, with a downscaler and services you
//	                          installed yourself: a normal run removes its own
//	                          at the end
//	E2E_SETUP_ONLY=operators  install the operators, check they are ready, and
//	                          stop without running any test, for other tools
//	                          that need the same operators on the cluster
//	E2E_CLEANUP_ONLY=1        remove the downscaler and the services a stopped
//	                          run left behind, without running any test
//	E2E_IMAGE_BUILD=local     build the downscaler on this machine, with its Go
//	                          build cache, and wrap it in a minimal image: much
//	                          faster for repeat local runs. The default builds
//	                          the release Dockerfile, which nothing else checks
//	                          before a release, so CI keeps the default
//	E2E_RESULTS=folder        where to save the downscaler's log at the end; the
//	                          make targets set it, next to Ginkgo's report
package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Where the tests run. Tests with a namespace of their own change these while
// they run (own_namespace_test.go).
var (
	testNamespace       = mainNamespace
	downscalerNamespace = "downscaler"
	release             = "gkd"
	deploymentName      = "gkd-go-kube-downscaler"
)

const (
	mainNamespace   = "downscaler-e2e"
	secondNamespace = mainNamespace + "-second"
	scanInterval    = 2 * time.Second

	certManagerVersion = "v1.21.3"
	rabbitmqVersion    = "v2.23.3"
	eckVersion         = "3.5.0"
	redisVersion       = "0.27.0"
	cnpgVersion        = "0.29.1"
	mongodbVersion     = "0.13.0"
)

// resources is what the downscaler manages in the tests: the operator kinds, and plain Deployments and
// StatefulSets, so operator-owned StatefulSets are seen by both scalers.
var resources = []string{
	"deployments", "statefulsets", "cnpgclusters", "mongodbcommunities",
	"rabbitmqclusters", "elasticsearches", "redis", "redisreplications", "redissentinels",
}

var localContext = regexp.MustCompile(`^(docker-desktop|kind-.+)$`)

// cluster holds the clients and the kubeconfig context every command is pinned to.
type cluster struct {
	context string
	kube    kubernetes.Interface
	client  ctrlclient.Client
}

var (
	k8s      *cluster
	repoRoot string
)

// TestMain handles the two settings that run no test. Everything else is up to
// Ginkgo (suite_test.go).
func TestMain(m *testing.M) {
	_, file, _, _ := runtime.Caller(0)
	repoRoot = filepath.Join(filepath.Dir(file), "..", "..")

	setUp, cleanUp := os.Getenv("E2E_SETUP_ONLY"), os.Getenv("E2E_CLEANUP_ONLY") == "1"
	if setUp == "" && !cleanUp {
		os.Exit(m.Run())
	}

	err := errProfile
	if err == nil {
		k8s, err = connect("")
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}

	if setUp != "" {
		os.Exit(setUpOnly(setUp))
	}

	os.Exit(cleanUpOnly())
}

// cleanUpOnly handles E2E_CLEANUP_ONLY: it removes what an earlier run left
// behind, whichever profile that run used, and runs no test.
func cleanUpOnly() int {
	if err := cleanUpAfterRun(); err != nil {
		fmt.Fprintln(os.Stderr, "e2e cleanup:", err)
		return 1
	}

	progress("nothing is left in %s; the operators are still installed", testNamespace)

	return 0
}

// setUpOnly handles E2E_SETUP_ONLY: it installs the operators, checks they are
// ready and runs no test.
func setUpOnly(only string) int {
	if only != "operators" {
		fmt.Fprintf(os.Stderr, "e2e: E2E_SETUP_ONLY=%q is not supported; use operators\n", only)
		return 1
	}

	if err := setUpOperators(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup:", err)
		return 1
	}

	return 0
}

var errNotLocal = errors.New("refusing to run against a context that is not a local cluster")

// connect builds clients for a kubeconfig context, or for the current one when
// the name is empty, after checking it is a local cluster.
func connect(name string) (*cluster, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()

	raw, err := rules.Load()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}

	if name == "" {
		name = raw.CurrentContext
	}

	if !localContext.MatchString(name) {
		return nil, fmt.Errorf("%w: %q (want docker-desktop or kind-*)", errNotLocal, name)
	}

	config, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("client config: %w", err)
	}

	// The checks read a lot at once. The client's default limit of 5 requests a
	// second would make them time out, so leave limiting to the API server.
	config.QPS = -1

	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}

	client, err := ctrlclient.New(config, ctrlclient.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		return nil, fmt.Errorf("controller-runtime client: %w", err)
	}

	return &cluster{context: name, kube: kube, client: client}, nil
}
