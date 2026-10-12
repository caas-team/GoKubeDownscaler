package scalable

import (
	"encoding/json"
	"math"
	"regexp"
	"testing"

	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/util"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestFilterExcluded(t *testing.T) { //nolint: maintidx// fine to read and understand
	t.Parallel()

	// define some example objects to use
	type ns struct {
		deployment1       Workload
		deployment2       Workload
		labeledDeployment Workload
		scaledObject      Workload
		job1              Workload
		job2              Workload
	}

	ns1 := ns{
		deployment1: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment1",
				Namespace: "Namespace1",
			},
		}}},
		deployment2: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment2",
				Namespace: "Namespace1",
			},
		}}},
		labeledDeployment: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "LabeledDeployment",
				Namespace: "Namespace1",
				Labels: map[string]string{
					"label": "value",
				},
			},
		}}},
	}
	ns2 := ns{
		deployment1: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment1",
				Namespace: "Namespace2",
			},
		}}},
	}
	ns3 := ns{
		deployment1: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment1",
				Namespace: "Namespace3",
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
			},
		}}},
		deployment2: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment2",
				Namespace: "Namespace3",
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
			},
		}}},
		scaledObject: &replicaScaledWorkload{&scaledObject{ScaledObject: &v1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ScaledObject1",
				Namespace: "Namespace3",
			},
			TypeMeta: metav1.TypeMeta{
				APIVersion: "keda.sh/v1alpha1",
				Kind:       "ScaledObject",
			},
			Spec: v1alpha1.ScaledObjectSpec{
				ScaleTargetRef: &v1alpha1.ScaleTarget{
					Name:       "Deployment2",
					APIVersion: "apps/v1",
					Kind:       "",
				},
			},
		}}},
		job1: &suspendScaledWorkload{&job{Job: &v1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Job1",
				Namespace: "Namespace3",
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion:         "batch/v1",
						Kind:               "CronJob",
						Name:               "CronJob1",
						UID:                "4a6e4a30-c474-4bc5-9bf5-47f29430fb41",
						Controller:         func() *bool { b := true; return &b }(),
						BlockOwnerDeletion: func() *bool { b := true; return &b }(),
					},
				},
			},
			TypeMeta: metav1.TypeMeta{
				APIVersion: "batch/v1",
				Kind:       "Job",
			},
		}}},
		job2: &suspendScaledWorkload{&job{Job: &v1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Job2",
				Namespace: "Namespace3",
			},
			TypeMeta: metav1.TypeMeta{
				APIVersion: "batch/v1",
				Kind:       "Job",
			},
		}}},
	}
	ns4 := ns{
		scaledObject: &replicaScaledWorkload{&scaledObject{
			ScaledObject: &v1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "scaledSlash",
					Namespace: "Namespace4",
				},
				TypeMeta: metav1.TypeMeta{
					APIVersion: "keda.sh/v1alpha1", // with slash here
					Kind:       "ScaledObject",
				},
				Spec: v1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &v1alpha1.ScaleTarget{
						Name:       "replicationControllerSlash",
						APIVersion: "v1", // with slash to trigger that branch
						Kind:       "ReplicationController",
					},
				},
			},
		}},
	}
	ns5 := ns{
		scaledObject: &replicaScaledWorkload{&scaledObject{
			ScaledObject: &v1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "scaledWithNoKindApiVersion",
					Namespace: "Namespace4",
				},
				TypeMeta: metav1.TypeMeta{
					APIVersion: "keda.sh/v1alpha1", // with slash here
					Kind:       "ScaledObject",
				},
				Spec: v1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &v1alpha1.ScaleTarget{
						Name: "defaultDeploy",
					},
				},
			},
		}},
	}
	ns6 := ns{
		deployment1: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Deployment",
				Namespace: "Namespace6",
			},
		}}},
		scaledObject: &replicaScaledWorkload{&scaledObject{ScaledObject: &v1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ScaledObject",
				Namespace: "Namespace6",
			},
			TypeMeta: metav1.TypeMeta{
				APIVersion: "keda.sh/v1alpha1",
				Kind:       "ScaledObject",
			},
			Spec: v1alpha1.ScaledObjectSpec{
				ScaleTargetRef: &v1alpha1.ScaleTarget{
					Name:       "Deployment",
					APIVersion: "apps/v1",
					Kind:       "Deployment",
				},
			},
		}}},
	}

	tests := []struct {
		name                      string
		workloads                 []Workload
		includeLabels             util.RegexList
		excludedNamespaces        util.RegexList
		excludedWorkloads         util.RegexList
		currentNamespaceToMetrics map[string]*metrics.NamespaceMetricsHolder
		want                      []Workload
	}{
		{
			name:               "none set",
			workloads:          []Workload{ns1.deployment1, ns1.deployment2, ns2.deployment1},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns1.deployment1, ns1.deployment2, ns2.deployment1},
		},
		{
			name:               "apiVersion without slash",
			workloads:          []Workload{ns4.scaledObject},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns4.scaledObject},
		},
		{
			name:               "apiVersion and kind not specified",
			workloads:          []Workload{ns5.scaledObject},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns5.scaledObject},
		},
		{
			name:               "includeLabels",
			workloads:          []Workload{ns1.deployment1, ns1.deployment2, ns1.labeledDeployment},
			includeLabels:      util.RegexList{regexp.MustCompile(".*")}, // match any label
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns1.labeledDeployment},
		},
		{
			name:               "excludeNamespaces",
			workloads:          []Workload{ns1.deployment1, ns1.deployment2, ns2.deployment1},
			includeLabels:      nil,
			excludedNamespaces: util.RegexList{regexp.MustCompile("Namespace1")}, // exclude Namespace1
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns2.deployment1},
		},
		{
			name:               "excludeWorkloads",
			workloads:          []Workload{ns1.deployment1, ns1.deployment2, ns2.deployment1},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  util.RegexList{regexp.MustCompile("Deployment1")}, // exclude Deployment1
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns1.deployment2},
		},
		{
			name:                      "excludeWorkloads with metrics disabled",
			workloads:                 []Workload{ns1.deployment1, ns1.deployment2, ns2.deployment1},
			includeLabels:             nil,
			excludedNamespaces:        nil,
			excludedWorkloads:         util.RegexList{regexp.MustCompile("Deployment1")}, // exclude Deployment1
			currentNamespaceToMetrics: nil,
			want:                      []Workload{ns1.deployment2},
		},
		{
			name:               "exclude scaled object scaled",
			workloads:          []Workload{ns3.deployment1, ns3.deployment2, ns3.scaledObject, ns1.deployment1, ns1.deployment2, ns2.deployment1},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns3.deployment1, ns3.scaledObject, ns1.deployment1, ns1.deployment2, ns2.deployment1},
		},
		{
			name:               "exclude managed by ownerReference",
			workloads:          []Workload{ns3.deployment1, ns3.deployment2, ns3.scaledObject, ns1.deployment1, ns3.job1, ns3.job2},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace1": {},
				"Namespace2": {},
				"Namespace3": {},
			},
			want: []Workload{ns3.deployment1, ns3.scaledObject, ns1.deployment1, ns3.job2},
		},
		{
			name:               "exclude scaled object target when workload typemeta is empty",
			workloads:          []Workload{ns6.deployment1, ns6.scaledObject},
			includeLabels:      nil,
			excludedNamespaces: nil,
			excludedWorkloads:  nil,
			currentNamespaceToMetrics: map[string]*metrics.NamespaceMetricsHolder{
				"Namespace6": {},
			},
			want: []Workload{ns6.scaledObject},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := FilterExcluded(
				test.workloads,
				test.includeLabels,
				util.ExcludeNamespaceFilter{Namespaces: test.excludedNamespaces},
				util.ExcludeWorkloadFilter{Workloads: test.excludedWorkloads},
				test.currentNamespaceToMetrics,
				nil,
				nil,
			)

			assert.Equal(t, test.want, got)
		})
	}
}

func TestFilterExcludedBySelector(t *testing.T) {
	t.Parallel()

	newDeployment := func(name, namespace string, labels map[string]string) Workload {
		return &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    labels,
			},
		}}}
	}

	excludedNs := newDeployment("excluded-ns-deploy", "ns-excluded", nil)
	kept := newDeployment("kept-deploy", "ns-kept", nil)
	labeledNs := newDeployment("labeled-ns-deploy", "ns-labeled", nil)
	labeledWorkload := newDeployment("labeled-deploy", "ns-kept", map[string]string{"exclude": "true"})

	namespaceScopes := map[string]*values.NamespaceScope{
		"ns-excluded": {Labels: map[string]string{"exclude": "true"}},
		"ns-kept":     {Labels: map[string]string{"exclude": "false"}},
		"ns-labeled":  {Labels: map[string]string{"exclude": "true"}},
	}

	namespaceSelector := util.LabelSelectorValue{}
	require.NoError(t, namespaceSelector.Set("exclude=true"))

	workloadSelector := util.LabelSelectorValue{}
	require.NoError(t, workloadSelector.Set("exclude=true"))

	tests := []struct {
		name            string
		workloads       []Workload
		namespaceFilter util.ExcludeNamespaceFilter
		workloadFilter  util.ExcludeWorkloadFilter
		scopes          map[string]*values.NamespaceScope
		want            []Workload
	}{
		{
			name:            "namespace selector excludes workloads of matching namespaces",
			workloads:       []Workload{excludedNs, kept, labeledNs},
			namespaceFilter: util.ExcludeNamespaceFilter{NamespaceSelector: namespaceSelector},
			scopes:          namespaceScopes,
			want:            []Workload{kept},
		},
		{
			name:            "namespace selector without namespace scope does not exclude",
			workloads:       []Workload{excludedNs, kept},
			namespaceFilter: util.ExcludeNamespaceFilter{NamespaceSelector: namespaceSelector},
			scopes:          nil,
			want:            []Workload{excludedNs, kept},
		},
		{
			name:           "workload selector excludes matching workloads",
			workloads:      []Workload{labeledWorkload, kept},
			workloadFilter: util.ExcludeWorkloadFilter{WorkloadSelector: workloadSelector},
			scopes:         namespaceScopes,
			want:           []Workload{kept},
		},
		{
			name:           "empty selectors exclude nothing",
			workloads:      []Workload{labeledWorkload, kept},
			workloadFilter: util.ExcludeWorkloadFilter{},
			scopes:         namespaceScopes,
			want:           []Workload{labeledWorkload, kept},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := FilterExcluded(
				test.workloads,
				nil,
				test.namespaceFilter,
				test.workloadFilter,
				nil,
				test.scopes,
				nil,
			)

			assert.Equal(t, test.want, got)
		})
	}
}

func TestIsExternallyScaled(t *testing.T) {
	t.Parallel()

	externallyScaled := []workloadIdentifier{
		{
			name:      "target",
			namespace: "ns-1",
			gvk: schema.GroupVersionKind{
				Group:   "apps",
				Version: "v1",
				Kind:    "Deployment",
			},
		},
	}

	tests := []struct {
		name     string
		workload Workload
		want     bool
	}{
		{
			name: "matches by name/namespace when workload GVK is empty",
			workload: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "ns-1"},
			}}},
			want: true,
		},
		{
			name: "does not match when workload GVK is populated and mismatched",
			workload: &replicaScaledWorkload{&deployment{Deployment: &appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
				ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "ns-1"},
			}}},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, isExternallyScaled(test.workload, externallyScaled))
		})
	}
}

func TestBroadcastJobParallelism(t *testing.T) {
	t.Parallel()

	limit := intstr.FromInt32(3)
	aboveDesired := intstr.FromInt32(10)
	percentage := intstr.FromString("50%")
	zero := intstr.FromInt32(0)
	invalid := intstr.FromString("invalid")

	tests := []struct {
		name        string
		parallelism *intstr.IntOrString
		desired     int32
		want        int32
	}{
		{name: "omitted means unlimited", desired: 5, want: 5},
		{name: "integer limits concurrency", parallelism: &limit, desired: 5, want: 3},
		{name: "limit is capped by desired", parallelism: &aboveDesired, desired: 5, want: 5},
		{name: "percentage is relative to desired and rounded up", parallelism: &percentage, desired: 5, want: 3},
		{name: "zero pauses job", parallelism: &zero, desired: 5, want: 0},
		{name: "invalid value uses unlimited semantics", parallelism: &invalid, desired: 5, want: 5},
		{name: "no desired pods", parallelism: &limit, desired: 0, want: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, broadcastJobParallelism(test.parallelism, test.desired))
		})
	}
}

func TestImagePullJobParallelism(t *testing.T) {
	t.Parallel()

	configured := intstr.FromInt32(5)
	numericString := intstr.FromString("5")
	zero := intstr.FromInt32(0)
	maximum := intstr.FromInt32(math.MaxInt32)
	negative := intstr.FromInt32(-1)
	invalidString := intstr.FromString("invalid")

	assert.Equal(t, int32(1), imagePullJobParallelism(nil))
	assert.Equal(t, int32(5), imagePullJobParallelism(&configured))
	assert.Equal(t, int32(5), imagePullJobParallelism(&numericString))
	assert.Equal(t, int32(0), imagePullJobParallelism(&zero))
	assert.Equal(t, int32(math.MaxInt32), imagePullJobParallelism(&maximum))
	assert.Equal(t, int32(1), imagePullJobParallelism(&negative))
	assert.Equal(t, int32(1), imagePullJobParallelism(&invalidString))
}

func TestIsSupportedOwnerKind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		kind string
		want bool
	}{
		{
			name: "cnpg cluster is supported",
			kind: cnpgClusterKind,
			want: true,
		},
		{
			name: "mariadb is supported",
			kind: mariaDBKind,
			want: true,
		},
		{
			name: "mongodb community is supported",
			kind: mongoDBCommunityKind,
			want: true,
		},
		{
			name: "unknown kind is not supported",
			kind: "SomeRandomKind",
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, isSupportedOwnerKind(test.kind))
		})
	}
}

func TestClearManagedFieldsPatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		original []metav1.ManagedFieldsEntry
		want     []string
	}{
		{
			name: "removes only the downscaler manager",
			original: []metav1.ManagedFieldsEntry{
				{Manager: "deployment-controller"},
				{Manager: goKubeDownscalerFieldManager},
				{Manager: "horizontal-pod-autoscaler"},
			},
			want: []string{"deployment-controller", "horizontal-pod-autoscaler"},
		},
		{
			name: "retains all entries when the downscaler is absent",
			original: []metav1.ManagedFieldsEntry{
				{Manager: "deployment-controller"},
			},
			want: []string{"deployment-controller"},
		},
		{
			name: "sends an explicit empty managed fields list when only the downscaler is present",
			original: []metav1.ManagedFieldsEntry{
				{Manager: goKubeDownscalerFieldManager},
			},
			want: []string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			patchData, err := clearManagedFieldsPatch(test.original)
			require.NoError(t, err)

			var patch struct {
				Metadata struct {
					ManagedFields []metav1.ManagedFieldsEntry `json:"managedFields"`
				} `json:"metadata"`
			}
			require.NoError(t, json.Unmarshal(patchData, &patch))

			got := make([]string, 0, len(patch.Metadata.ManagedFields))
			for _, managedField := range patch.Metadata.ManagedFields {
				got = append(got, managedField.Manager)
			}

			assert.Equal(t, test.want, got)
		})
	}
}
