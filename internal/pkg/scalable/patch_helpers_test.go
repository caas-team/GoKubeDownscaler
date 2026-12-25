package scalable

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	jsonpatch "github.com/evanphx/json-patch/v5"
	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type patchOptionsClient struct {
	ctrlclient.Client
	options ctrlclient.PatchOptions
}

func (c *patchOptionsClient) Patch(_ context.Context, _ ctrlclient.Object, _ ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
	for _, opt := range opts {
		opt.ApplyToPatch(&c.options)
	}

	return nil
}

// TestControllerRuntimeApplyPatchOptions checks ownership options for managed applies and cleanup patches.
func TestControllerRuntimeApplyPatchOptions(t *testing.T) {
	t.Parallel()

	force := true

	tests := []struct {
		name         string
		patchType    types.PatchType
		patch        []byte
		manageFields bool
		want         metav1.PatchOptions
	}{
		{
			name:         "apply claims ownership",
			patchType:    types.ApplyPatchType,
			patch:        []byte(`{}`),
			manageFields: true,
			want:         metav1.PatchOptions{FieldManager: "gokubedownscaler", Force: &force},
		},
		{name: "JSON patch does not claim ownership", patchType: types.JSONPatchType, patch: []byte(`[]`)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := &patchOptionsClient{}
			err := patchControllerRuntimeObject(
				client, &unstructured.Unstructured{}, testCase.patchType, testCase.patch, testCase.manageFields, t.Context(),
			)
			require.NoError(t, err)
			assert.Equal(t, testCase.want, *client.options.AsPatchOptions())
		})
	}
}

// TestScaledObjectApplyPatch checks the annotation-only apply payload and field ownership on scale-down.
func TestScaledObjectApplyPatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		annotations map[string]string
		original    string
	}{
		{name: "unpaused", original: "-1"},
		{name: "previously paused", annotations: map[string]string{annotationKedaPausedReplicas: "5"}, original: "5"},
		{
			name: "reapply retains original state",
			annotations: map[string]string{
				annotationKedaPausedReplicas: "5", annotationOriginalReplicas: "5", "other": "keep",
			},
			original: "5",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			object := &kedav1alpha1.ScaledObject{
				TypeMeta:   metav1.TypeMeta{APIVersion: "keda.sh/v1alpha1", Kind: "ScaledObject"},
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", Annotations: testCase.annotations},
			}
			raw, err := json.Marshal(object)
			require.NoError(t, err)

			workload := &replicaScaledWorkload{&scaledObject{object}}
			summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
			require.NoError(t, err)
			require.True(t, summary.IsUpdateNeeded)

			var apply unstructured.Unstructured
			require.NoError(t, json.Unmarshal(summary.PatchData.ApplyPatch, &apply))
			assert.Equal(t, map[string]any{
				"apiVersion": "keda.sh/v1alpha1",
				"kind":       "ScaledObject",
				"metadata": map[string]any{
					"name": "demo", "namespace": "default",
					"annotations": map[string]any{
						annotationKedaPausedReplicas: "0",
						annotationOriginalReplicas:   testCase.original,
					},
				},
			}, apply.Object)

			gvk := schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}
			scheme := runtime.NewScheme()
			scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
			manager, err := managedfields.NewDefaultFieldManager(
				managedfields.NewDeducedTypeConverter(), scheme, scheme, scheme, gvk, gvk.GroupVersion(), "", nil,
			)
			require.NoError(t, err)
			var live unstructured.Unstructured
			require.NoError(t, json.Unmarshal(raw, &live))
			result, err := manager.Apply(&live, &apply, "gokubedownscaler", true)
			require.NoError(t, err)

			applied := result.(*unstructured.Unstructured)
			assert.Equal(t, "0", applied.GetAnnotations()[annotationKedaPausedReplicas])
			assert.Equal(t, testCase.original, applied.GetAnnotations()[annotationOriginalReplicas])

			if testCase.annotations["other"] != "" {
				assert.Equal(t, "keep", applied.GetAnnotations()["other"])
			}
			var ownedFields *metav1.FieldsV1

			for _, entry := range applied.GetManagedFields() {
				if entry.Manager == "gokubedownscaler" && entry.Operation == metav1.ManagedFieldsOperationApply {
					ownedFields = entry.FieldsV1
				}
			}

			require.NotNil(t, ownedFields)
			assert.Contains(t, ownedFields.GetRawString(), annotationKedaPausedReplicas)
			assert.Contains(t, ownedFields.GetRawString(), annotationOriginalReplicas)
		})
	}
}

// TestRepeatedServerSideApplyPreservesOriginalReplicas uses Kubernetes field management to check
// that a forced reapply resolves a GitOps conflict without losing the saved replica count.
func TestRepeatedServerSideApplyPreservesOriginalReplicas(t *testing.T) {
	t.Parallel()

	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	manager, err := managedfields.NewDefaultFieldManager(
		managedfields.NewDeducedTypeConverter(), scheme, scheme, scheme, gvk, gvk.GroupVersion(), "", nil,
	)
	require.NoError(t, err)

	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "demo", "namespace": "default", "resourceVersion": "10"},
		"spec":     map[string]any{"replicas": int64(5)},
	}}
	firstApply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "demo", "namespace": "default", "annotations": map[string]any{
			"downscaler/original-replicas": "5",
		}},
		"spec": map[string]any{"replicas": int64(0)},
	}}
	firstResult, err := manager.Apply(live, firstApply, "gokubedownscaler", true)
	require.NoError(t, err)

	updated := firstResult.(*unstructured.Unstructured).DeepCopy()
	require.NoError(t, unstructured.SetNestedField(updated.Object, int64(5), "spec", "replicas"))
	updatedObject, err := manager.Update(firstResult, updated, "gitops")
	require.NoError(t, err)

	updated = updatedObject.(*unstructured.Unstructured)

	raw, err := json.Marshal(updated)
	require.NoError(t, err)
	workload, err := ParseWorkloadFromRawObject("deployment", raw)
	require.NoError(t, err)
	summary, err := workload.ScaleDown(values.AbsoluteReplicas(0), nil)
	require.NoError(t, err)
	require.True(t, summary.IsUpdateNeeded)
	var secondApply unstructured.Unstructured
	require.NoError(t, json.Unmarshal(summary.PatchData.ApplyPatch, &secondApply))
	secondApply.SetResourceVersion("9")
	_, err = manager.Apply(updated.DeepCopy(), secondApply.DeepCopy(), "gokubedownscaler", false)
	require.True(t, apierrors.IsConflict(err), "another manager owns the replicas field")
	result, err := manager.Apply(updated, &secondApply, "gokubedownscaler", true)
	require.NoError(t, err)

	applied := result.(*unstructured.Unstructured)
	assert.Equal(t, "5", applied.GetAnnotations()["downscaler/original-replicas"])
	assert.Equal(t, "9", applied.GetResourceVersion())
	assert.Condition(t, func() bool {
		for _, entry := range applied.GetManagedFields() {
			if entry.Manager == "gokubedownscaler" && entry.Operation == metav1.ManagedFieldsOperationApply {
				return true
			}
		}

		return false
	})

	replicas, found, err := unstructured.NestedInt64(applied.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	assert.Zero(t, replicas)
}

// TestManagedFieldsResetPatch checks that cleanup preserves other owners and rejects stale versions.
func TestManagedFieldsResetPatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		raw             string
		fields          []metav1.ManagedFieldsEntry
		resourceVersion string
		want            []string
		wantErr         bool
	}{
		{
			name:            "no existing managed fields",
			raw:             `{"metadata":{"resourceVersion":"10"}}`,
			resourceVersion: "10",
			want:            []string{},
		},
		{
			name: "preserves other managers",
			raw:  `{"metadata":{"resourceVersion":"10","managedFields":[{"manager":"gitops"},{"manager":"gokubedownscaler"}]}}`,
			fields: []metav1.ManagedFieldsEntry{
				{Manager: "gitops"},
				{Manager: "gokubedownscaler"},
			},
			resourceVersion: "10",
			want:            []string{"gitops"},
		},
		{name: "missing resource version", wantErr: true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			data, err := PrependManagedFieldsResetJSONPatch([]byte(`[]`), testCase.fields, testCase.resourceVersion)
			if testCase.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			patch, err := jsonpatch.DecodePatch(data)
			require.NoError(t, err)
			result, err := patch.Apply([]byte(testCase.raw))
			require.NoError(t, err)
			var object struct {
				Metadata struct {
					ManagedFields []metav1.ManagedFieldsEntry `json:"managedFields"`
				} `json:"metadata"`
			}
			require.NoError(t, json.Unmarshal(result, &object))

			managers := make([]string, 0, len(object.Metadata.ManagedFields))
			for _, entry := range object.Metadata.ManagedFields {
				managers = append(managers, entry.Manager)
			}

			assert.Equal(t, testCase.want, managers)

			_, err = patch.Apply([]byte(`{"metadata":{"resourceVersion":"11"}}`))
			assert.Error(t, err, "stale patches must not replace newer managed fields")
		})
	}
}

func assertJSONPatchTransforms(t *testing.T, original any, patchData PatchData, expected any) {
	t.Helper()

	t.Logf("patchData: %s", patchData.JSONPatch)

	if len(patchData.JSONPatch) == 0 {
		assert.Equal(t, expected, original)
		return
	}

	originalJSON, err := json.Marshal(original)
	require.NoError(t, err)

	expectedJSON, err := json.Marshal(expected)
	require.NoError(t, err)

	patch, err := jsonpatch.DecodePatch(patchData.JSONPatch)
	require.NoError(t, err)

	actualJSON, err := patch.Apply(originalJSON)
	require.NoError(t, err)

	var actualObject any
	require.NoError(t, json.Unmarshal(actualJSON, &actualObject))

	var expectedObject any
	require.NoError(t, json.Unmarshal(expectedJSON, &expectedObject))

	assert.Equal(t, expectedObject, actualObject)
}
