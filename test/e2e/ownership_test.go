//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// createdByLabel marks the downscaler's namespace when this suite created it.
// The cleanup only removes it then, so one someone else made is left alone.
const createdByLabel = "e2e.downscaler/created-by"

// runAnnotation is on the pods of every downscaler the suite installs.
const runAnnotation = "e2e-run"

// namespaceExists says whether a namespace is there and not being deleted.
func namespaceExists(ctx context.Context, name string) (bool, error) {
	namespace, err := k8s.kube.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("look up namespace %s: %w", name, err)
	}

	return namespace.DeletionTimestamp == nil, nil
}

// markCreated labels a namespace as created by this suite, when it wasn't
// there before the step that created it.
func markCreated(ctx context.Context, name string, existedBefore bool) error {
	if existedBefore {
		return nil
	}

	patch := fmt.Sprintf(`{"metadata":{"labels":{%q:"e2e"}}}`, createdByLabel)

	_, err := k8s.kube.CoreV1().Namespaces().Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("mark namespace %s as created by the e2e suite: %w", name, err)
	}

	return nil
}

// createdBySuite says whether a namespace carries the suite's label. A missing
// namespace is not the suite's to remove.
func createdBySuite(ctx context.Context, name string) (bool, error) {
	namespace, err := k8s.kube.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("look up namespace %s: %w", name, err)
	}

	return namespace.Labels[createdByLabel] != "", nil
}

// releaseOwner says who installed the downscaler release in the cluster.
type releaseOwner int

const (
	noRelease releaseOwner = iota
	suiteRelease
	otherRelease
)

// errNotSuites is returned when the downscaler release belongs to someone else.
var errNotSuites = errors.New("wasn't installed by the e2e suite")

// downscalerRelease says whether there is a downscaler release and whether this
// suite installed it: the suite always gives its pods runAnnotation.
func downscalerRelease() (releaseOwner, error) {
	releases, err := helmReleases(downscalerNamespace, "^"+release+"$")
	if err != nil || len(releases) == 0 {
		return noRelease, err
	}

	out, err := helmOutput("get", "values", release, "-n", downscalerNamespace, "-o", "json")
	if err != nil {
		return otherRelease, fmt.Errorf("read the values of release %s: %w", release, err)
	}

	var values struct {
		PodAnnotations map[string]string `json:"podAnnotations"`
	}

	if err := json.Unmarshal(out, &values); err != nil {
		return otherRelease, fmt.Errorf("read the values of release %s: %w", release, err)
	}

	if values.PodAnnotations[runAnnotation] != "" {
		return suiteRelease, nil
	}

	return otherRelease, nil
}
