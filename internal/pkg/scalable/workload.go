package scalable

import (
	"context"
	"fmt"
	"log/slog"

	argocd "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	argo "github.com/argoproj/argo-rollouts/pkg/client/clientset/versioned"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	keda "github.com/kedacore/keda/v2/pkg/generated/clientset/versioned"
	kruise "github.com/openkruise/kruise/pkg/client/clientset/versioned"
	monitoring "github.com/prometheus-operator/prometheus-operator/pkg/client/versioned"
	"github.com/wI2L/jsondiff"
	zalando "github.com/zalando-incubator/stackset-controller/pkg/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	gatewayapi "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

// getResourceFunc is a function that gets a specific resource as a Workload.
type getResourceFunc func(namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error)

// GetWorkloads gets all workloads of the given resource in the cluster.
func GetWorkloads(resource, namespace string, clientsets *Clientsets, ctx context.Context) ([]Workload, error) {
	resourceFuncMap := map[string]getResourceFunc{
		"deployments":              getDeployments,
		"statefulsets":             getStatefulSets,
		"cronjobs":                 getCronJobs,
		"jobs":                     getJobs,
		"daemonsets":               getDaemonSets,
		"poddisruptionbudgets":     getPodDisruptionBudgets,
		"horizontalpodautoscalers": getHorizontalPodAutoscalers,
		"scaledobjects":            getScaledObjects,
		"rollouts":                 getRollouts,
		"stacks":                   getStacks,
		"prometheuses":             getPrometheuses,
		"autoscalingrunnersets":    getAutoscalingRunnerSets,
		"services":                 getServices,
		"awsnlbservices":           getAWSNLBServices,
		"awselbservices":           getAWSELBServices,
		"ingresses":                getIngresses,
		"gateways":                 getGateways,
		"postgresqls":              getPostgresqls,
		"mongodbcommunities":       getMongoDBCommunities,
		"cnpgclusters":             getCnpgClusters,
		"mariadbs":                 getMariaDBs,
		"rabbitmqclusters":         getRabbitmqClusters,
		"elasticsearches":          getElasticsearches,
		"redis":                    getRedis,
		"redisreplications":        getRedisReplications,
		"redissentinels":           getRedisSentinels,
		"kustomizations":           getKustomization,
		"kafkaconnects":            getKafkaConnects,
		"kafkamirrormaker2s":       getKafkaMirrorMaker2s,
		"kafkabridges":             getKafkaBridges,
		"kruisestatefulsets":       getAdvancedStatefulSets,
		"advancedstatefulsets":     getAdvancedStatefulSets,
		"advancedcronjobs":         getAdvancedCronJobs,
		"advanceddaemonsets":       getAdvancedDaemonSets,
		"broadcastjobs":            getBroadcastJobs,
		"imagepulljobs":            getImagePullJobs,
		"clonesets":                getCloneSets,
		"helmreleases":             getHelmReleases,
		"applications":             getApplications,
	}

	resourceFunc, exists := resourceFuncMap[resource]
	if !exists {
		return nil, newInvalidResourceError(resource)
	}

	workloads, err := resourceFunc(namespace, clientsets, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get workloads of type %q: %w", resource, err)
	}

	return workloads, nil
}

// parseWorkloadFunc is a function that parses a specific admission review as a Workload.
type parseWorkloadFunc func(rawObject []byte) (Workload, error)

// ParseWorkloadFromRawObject parse the admission review and returns the workloads.
//
//nolint:ireturn // this function should return an interface type
func ParseWorkloadFromRawObject(resource string, rawObject []byte) (Workload, error) {
	parseWorkloadFuncMap := map[string]parseWorkloadFunc{
		"deployment":              parseDeploymentFromBytes,
		"statefulset":             parseStatefulSetFromBytes,
		"cronjob":                 parseCronJobFromBytes,
		"job":                     parseJobFromBytes,
		"daemonset":               parseDaemonSetFromBytes,
		"poddisruptionbudget":     parsePodDisruptionBudgetFromBytes,
		"horizontalpodautoscaler": parseHorizontalPodAutoscalerFromBytes,
		"scaledobject":            parseScaledObjectFromBytes,
		"rollout":                 parseRolloutFromBytes,
		"stack":                   parseStackFromBytes,
		"prometheus":              parsePrometheusFromBytes,
		"autoscalingrunnerset":    parseAutoscalingRunnerSetFromBytes,
		"service":                 parseServiceFromBytes,
		"awsnlbservice":           parseServiceFromBytes,
		"awselbservice":           parseServiceFromBytes,
		"ingress":                 parseIngressFromBytes,
		"gateway":                 parseGatewayFromBytes,
		"postgresql":              parsePostgresqlFromBytes,
		"mongodbcommunity":        parseMongoDBCommunityFromBytes,
		"cluster":                 parseCnpgClusterFromBytes,
		"mariadb":                 parseMariaDBFromBytes,
		"rabbitmqcluster":         parseRabbitmqClusterFromBytes,
		"elasticsearch":           parseElasticsearchFromBytes,
		"redis":                   parseRedisFromBytes,
		"redisreplication":        parseRedisReplicationFromBytes,
		"redissentinel":           parseRedisSentinelFromBytes,
		"kustomization":           parseKustomizationFromBytes,
		"kafkaconnect":            parseKafkaConnectFromBytes,
		"kafkamirrormaker2":       parseKafkaMirrorMaker2FromBytes,
		"kafkabridge":             parseKafkaBridgeFromBytes,
		"advancedcronjob":         parseAdvancedCronJobFromBytes,
		"advanceddaemonset":       parseAdvancedDaemonSetFromBytes,
		"broadcastjob":            parseBroadcastJobFromBytes,
		"imagepulljob":            parseImagePullJobFromBytes,
		"advancedstatefulsets":    parseKruiseStatefulSetFromBytes,
		"clonesets":               parseCloneSetFromBytes,
		"application":             parseApplicationFromBytes,
		"helmreleases":            parseHelmReleaseFromBytes,
	}

	parseFunc, exists := parseWorkloadFuncMap[resource]
	if !exists {
		return nil, newInvalidResourceError(resource)
	}

	workload, err := parseFunc(rawObject)
	if err != nil {
		return nil, fmt.Errorf("failed to parse workloads of type %q: %w from admission request", resource, err)
	}

	return workload, nil
}

type ParentWorkload interface {
	GetChildren(ctx context.Context, clientsets *Clientsets) ([]Workload, error)
}

type PercentageWorkload interface {
	AllowPercentageReplicas() bool
}

// MustScaleChildrenWorkload is implemented by a ParentWorkload whose own scaling has no effect
// unless its children are scaled too (e.g. an operator that stops reconciling its child
// StatefulSet once its own replica count is scaled down), so its children must be scaled regardless
// of the scale-children scope setting.
type MustScaleChildrenWorkload interface {
	MustScaleChildren() bool
}

// upscaleReplicasResolver is implemented by a replicaScaledResource whose operator does not accept
// every replica count when scaling up.
type upscaleReplicasResolver interface {
	// getUpscaleReplicas returns the replicas to scale up to, given the original replicas.
	getUpscaleReplicas(originalReplicas int32, logger *slog.Logger) (int32, error)
}

// downscaleReplicasValidator is implemented by a valueScaledResource that only allows certain downscale
// replicas, because its children are scaled to the same number.
type downscaleReplicasValidator interface {
	// validateDownscaleReplicas returns an error if the resource can't be scaled down to the given replicas.
	validateDownscaleReplicas(downscaleReplicas values.Replicas) error
}

// MustScaleChildren reports whether workload's children must be scaled regardless of the
// scale-children scope setting.
func MustScaleChildren(workload Workload) bool {
	must, ok := workload.(MustScaleChildrenWorkload)
	return ok && must.MustScaleChildren()
}

// scalableResource provides all functions needed to scale any type of resource.
type scalableResource interface {
	// GetAnnotations gets the annotations of the resource
	GetAnnotations() map[string]string
	// GetNamespace gets the namespace of the resource
	GetNamespace() string
	// GetName gets the name of the resource
	GetName() string
	// GetUID gets the uid of the workload
	GetUID() types.UID
	// GetLabels gets the labels of the workload
	GetLabels() map[string]string
	// GetCreationTimestamp gets the creation timestamp of the workload
	GetCreationTimestamp() metav1.Time
	// SetAnnotations sets the annotations on the resource. Changes won't be made on Kubernetes until update() is called
	SetAnnotations(annotations map[string]string)
	// GroupVersionKind gets the group version kind of the workload
	GroupVersionKind() schema.GroupVersionKind
	// GetOwnerReferences gets the owner references of the workload
	GetOwnerReferences() []metav1.OwnerReference
	// Reget regets the workload to ensure the latest state
	Reget(clientsets *Clientsets, ctx context.Context) error
}

// Workload provides all functions needed to scale the workload.
type Workload interface {
	scalableResource
	// Update updates the resource with all changes made to it. It should only be called once on a resource
	Update(clientsets *Clientsets, ctx context.Context) error
	// ScaleUp scales up the workload.
	ScaleUp(logger *slog.Logger) (scalingSummary, error)
	// ScaleDown scales down the workload
	ScaleDown(downscaleReplicas values.Replicas, logger *slog.Logger) (scalingSummary, error)
	// LogUpscaleSuccessful logs a successful upscale, including dry-run operations.
	LogUpscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger)
	// LogDownscaleSuccessful logs a successful downscale, including dry-run operations.
	LogDownscaleSuccessful(summary *scalingSummary, dryRun bool, logger *slog.Logger)
	// Copy creates a deep copy of the workload
	Copy() (Workload, error)
	// Compare compares the workload with another workload and returns the differences as a jsondiff.Patch
	Compare(workloadCopy Workload) (jsondiff.Patch, error)
}

type Clientsets struct {
	Kubernetes *kubernetes.Clientset
	Keda       *keda.Clientset
	Argo       *argo.Clientset
	Zalando    *zalando.Clientset
	Monitoring *monitoring.Clientset
	Gateway    *gatewayapi.Clientset
	Client     ctrlclient.Client
	Kruise     *kruise.Clientset
	ArgoCD     *argocd.Clientset
}
