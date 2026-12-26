//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// fieldOwner is the name the setup applies objects under. Forcing ownership
// lets it take over fields set earlier by kubectl or by hand.
const fieldOwner = "gokubedownscaler-e2e"

var errDownload = errors.New("download failed")

// applyManifests applies every object in the YAML documents with server-side
// apply. Namespaced objects that name no namespace go in namespace.
func applyManifests(ctx context.Context, manifests []byte, namespace string) error {
	objects, err := decodeManifests(manifests)
	if err != nil {
		return err
	}

	for _, object := range objects {
		if err := applyObject(ctx, object, namespace); err != nil {
			return err
		}
	}

	return nil
}

// decodeManifests reads every object in the YAML documents.
func decodeManifests(manifests []byte) ([]*unstructured.Unstructured, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)

	var objects []*unstructured.Unstructured

	for {
		object := &unstructured.Unstructured{}

		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}

		if err != nil {
			return nil, fmt.Errorf("read the manifests: %w", err)
		}

		if len(object.Object) > 0 { // skip empty documents, such as a leading "---"
			objects = append(objects, object)
		}
	}
}

func applyObject(ctx context.Context, object *unstructured.Unstructured, namespace string) error {
	namespaced, err := k8s.client.IsObjectNamespaced(object)
	if err != nil {
		return fmt.Errorf("%s %s: %w", object.GetKind(), object.GetName(), err)
	}

	if namespaced && object.GetNamespace() == "" {
		object.SetNamespace(namespace)
	}

	name := object.GetName()
	if object.GetNamespace() != "" {
		name = object.GetNamespace() + "/" + name
	}

	err = k8s.client.Apply(ctx, ctrlclient.ApplyConfigurationFromUnstructured(object),
		ctrlclient.FieldOwner(fieldOwner), ctrlclient.ForceOwnership)
	if err != nil {
		return fmt.Errorf("apply %s %s: %w", object.GetKind(), name, err)
	}

	fmt.Fprintf(output, "         | applied %s %s\n", object.GetKind(), name)

	return nil
}

// applyFile applies a manifest file.
func applyFile(ctx context.Context, path, namespace string) error {
	fmt.Fprintf(output, "         $ apply %s\n", path)

	manifests, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	if err := applyManifests(ctx, manifests, namespace); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	return nil
}

// applyURL downloads a manifest and applies it.
func applyURL(ctx context.Context, url string) error {
	fmt.Fprintf(output, "         $ apply %s\n", url)

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s: %w", url, response.Status, errDownload)
	}

	manifests, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}

	return applyManifests(ctx, manifests, "")
}
