//go:build e2e

package e2e

import (
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// This is the one list of the services in the test namespace: what they are
// called, how to see that they are scaled down, scaled up and healthy.

type target struct {
	gvk  schema.GroupVersionKind
	name string
}

func (t target) String() string { return t.gvk.Kind + " " + t.name }

// service is one operator's services in the test namespace. down and up are
// functions, because the replicas are only known after the setup.
type service struct {
	operator string // matches a data probe in data_test.go
	targets  []target
	down, up func() []checkGroup
	healthy  []check // from the status its operator reports
}

// allServices is what runs in the test namespace, unless tests with a namespace
// of their own need less (own_namespace_test.go).
var (
	allServices     = []func() service{rabbitmq, elasticsearch, redis, postgres, mongodb}
	runningServices = allServices
)

func services() []service {
	list := make([]service, 0, len(runningServices))
	for _, s := range runningServices {
		list = append(list, s())
	}

	return list
}

// allTargets is every operator's services in the test namespace.
func allTargets() []target {
	var targets []target
	for _, s := range services() {
		targets = append(targets, s.targets...)
	}

	return targets
}

func rabbitmq() service {
	return service{
		operator: "rabbitmq",
		targets:  []target{{rabbitmqClusterGVK, "rabbit"}},
		down: func() []checkGroup {
			return []checkGroup{{"RabbitmqCluster rabbit is scaled down", []check{
				crInt(rabbitmqClusterGVK, "rabbit", 0, "spec", "replicas"),
				crAnnotation(rabbitmqClusterGVK, "rabbit", originalReplicas, itoa(active.copies)),
				stsAt("rabbit-server", 0),
			}}}
		},
		up: func() []checkGroup {
			return []checkGroup{{"RabbitmqCluster rabbit is scaled up", []check{
				crInt(rabbitmqClusterGVK, "rabbit", active.copies, "spec", "replicas"),
				crAnnotation(rabbitmqClusterGVK, "rabbit", originalReplicas, ""),
				stsAt("rabbit-server", active.copies),
			}}}
		},
		healthy: []check{
			stsReady("RabbitMQ", "rabbit-server"),
			crConditionsTrue(rabbitmqClusterGVK, "RabbitMQ", "rabbit", "AllReplicasReady", "ClusterAvailable"),
		},
	}
}

func elasticsearch() service {
	return annotated("elasticsearch", elasticServices, append(stsAllReady("Elasticsearch", elasticStatefulSet),
		crFieldsAre(elasticsearchGVK, "Elasticsearch", "search",
			fieldIs{path: "status.phase", want: "Ready"}, fieldIs{path: "status.health", want: "green"})))
}

func redis() service {
	healthy := stsAllReady("Redis", redisStatefulSets()...)
	for _, name := range redisReplications() {
		healthy = append(healthy, crFieldSet(redisReplicationGVK, "Redis", name, "status.masterNode"))
	}

	return annotated("redis", redisServices, healthy)
}

func postgres() service {
	pg := target{cnpgClusterGVK, "pg"}

	return service{
		operator: "postgres",
		targets:  []target{pg},
		down: func() []checkGroup {
			return []checkGroup{{"Cluster pg is scaled down", []check{
				crAnnotation(cnpgClusterGVK, "pg", cnpgHibernation, "on"),
				podsGone(pg),
			}}}
		},
		up: func() []checkGroup {
			return []checkGroup{{"Cluster pg is scaled up", []check{crAnnotation(cnpgClusterGVK, "pg", cnpgHibernation, "off")}}}
		},
		healthy: []check{
			crFieldsAre(cnpgClusterGVK, "PostgreSQL", "pg", fieldIs{path: "status.phase", want: "Cluster in healthy state"}),
			cnpgInstancesReady(),
		},
	}
}

func mongodb() service {
	return service{
		operator: "mongodb",
		targets:  []target{{mongoDBCommunityGVK, "mongo"}},
		down: func() []checkGroup {
			return []checkGroup{{"MongoDBCommunity mongo is scaled down", []check{
				crInt(mongoDBCommunityGVK, "mongo", 0, "spec", "members"),
				crAnnotation(mongoDBCommunityGVK, "mongo", originalReplicas, itoa(active.copies)),
				stsAt("mongo", 0),
				stsAnnotationIs("mongo", originalReplicas, itoa(shared.Replicas["mongo"])),
			}}}
		},
		up: func() []checkGroup {
			return []checkGroup{{"MongoDBCommunity mongo is scaled up", []check{
				crInt(mongoDBCommunityGVK, "mongo", active.copies, "spec", "members"),
				stsAt("mongo", shared.Replicas["mongo"]),
			}}}
		},
		healthy: []check{
			crFieldsAre(mongoDBCommunityGVK, "MongoDB", "mongo", fieldIs{path: "status.phase", want: "Running"}),
			stsReady("MongoDB", "mongo"),
		},
	}
}

// health is what "healthy" means for the service, as one line in the output.
func (s service) health() checkGroup {
	name := s.operator + " is healthy, with one pod each"
	if active.copies > 1 {
		name = fmt.Sprintf("%s is healthy, with %d pods each on their own node", s.operator, active.copies)
	}

	checks := slices.Clone(s.healthy)
	for _, t := range s.targets {
		checks = append(checks, hasItsPods(t))
	}

	return checkGroup{name, checks}
}

// everythingDown and everythingUp cover every service and the web Deployment.
func everythingDown() []checkGroup {
	groups := []checkGroup{single(deploymentAt("web", 0))}
	for _, s := range services() {
		groups = append(groups, s.down()...)
	}

	return groups
}

func everythingUp() []checkGroup {
	groups := []checkGroup{single(deploymentAt("web", active.copies))}
	for _, s := range services() {
		groups = append(groups, s.up()...)
	}

	return append(groups, single(check{"no " + originalReplicas + " annotations are left", noOriginalAnnotations}))
}

func everythingHealthy() []checkGroup {
	groups := []checkGroup{{"the Deployments are healthy", []check{deploymentReady("web"), deploymentReady("web-excluded")}}}
	for _, s := range services() {
		groups = append(groups, s.health())
	}

	return groups
}

// annotated is an operator's services that the downscaler scales by annotating
// them and then scaling their StatefulSets.
func annotated(operator string, list func() []annotatedService, healthy []check) service {
	var targets []target
	for _, s := range list() {
		targets = append(targets, target{s.gvk, s.name})
	}

	return service{
		operator: operator,
		targets:  targets,
		down:     func() []checkGroup { return downGroups(list()) },
		up:       func() []checkGroup { return upGroups(list()) },
		healthy:  healthy,
	}
}

func downGroups(services []annotatedService) []checkGroup {
	groups := make([]checkGroup, 0, len(services))
	for _, s := range services {
		groups = append(groups, checkGroup{fmt.Sprintf("%s %s is scaled down", s.gvk.Kind, s.name), s.down()})
	}

	return groups
}

func upGroups(services []annotatedService) []checkGroup {
	groups := make([]checkGroup, 0, len(services))
	for _, s := range services {
		groups = append(groups, checkGroup{fmt.Sprintf("%s %s is scaled up", s.gvk.Kind, s.name), s.up()})
	}

	return groups
}

// annotatedService is a service the downscaler scales by annotating its custom
// resource and then scaling its StatefulSets.
type annotatedService struct {
	gvk          schema.GroupVersionKind
	name         string
	annotation   string
	upValue      string           // of the annotation while the service is up; "" means it is absent
	statefulSets map[string]int64 // each with its replicas while the service is up
	keeps        []check          // what scaling must never change
}

func (s annotatedService) down() []check {
	checks := append([]check{crAnnotation(s.gvk, s.name, s.annotation, "true")}, s.keeps...)

	for _, name := range slices.Sorted(maps.Keys(s.statefulSets)) {
		checks = append(checks, stsAt(name, 0), stsAnnotationIs(name, originalReplicas, itoa(s.statefulSets[name])))
	}

	return checks
}

func (s annotatedService) up() []check {
	checks := append([]check{crAnnotation(s.gvk, s.name, s.annotation, s.upValue)}, s.keeps...)

	for _, name := range slices.Sorted(maps.Keys(s.statefulSets)) {
		checks = append(checks, stsAt(name, s.statefulSets[name]))
	}

	return checks
}

func elasticServices() []annotatedService {
	return []annotatedService{{
		gvk: elasticsearchGVK, name: "search", annotation: eckPause, upValue: "false",
		statefulSets: replicasOf(elasticStatefulSet),
	}}
}

func redisServices() []annotatedService {
	services := []annotatedService{{
		gvk: redisSentinelGVK, name: "redis-sentinel", annotation: redisSentinelSkip,
		statefulSets: replicasOf("redis-sentinel-sentinel"),
		keeps:        []check{crInt(redisSentinelGVK, "redis-sentinel", active.copies, "spec", "clusterSize")},
	}, {
		gvk: redisGVK, name: "redis-standalone", annotation: redisSkip,
		statefulSets: replicasOf("redis-standalone"),
	}}

	for _, name := range redisReplications() {
		services = append(services, annotatedService{
			gvk: redisReplicationGVK, name: name, annotation: redisReplicationSkip,
			statefulSets: replicasOf(replicationStatefulSets(name)...),
			keeps:        []check{crInt(redisReplicationGVK, name, active.copies, "spec", "clusterSize")},
		})
	}

	return services
}

const elasticStatefulSet = "search-es-default"

// redisReplications is the name of each RedisReplication. The one with Sentinel
// built in owns two StatefulSets, so it is only in the HA setup.
func redisReplications() []string {
	if active.copies > 1 {
		return []string{"redis-replication", "redis-builtin"}
	}

	return []string{"redis-replication"}
}

// replicationStatefulSets is every StatefulSet a RedisReplication owns.
func replicationStatefulSets(name string) []string {
	if name == "redis-builtin" {
		return []string{name, name + "-s"}
	}

	return []string{name}
}

func redisStatefulSets() []string {
	names := []string{"redis-sentinel-sentinel", "redis-standalone"}
	for _, name := range redisReplications() {
		names = append(names, replicationStatefulSets(name)...)
	}

	return names
}

// replicasOf is each StatefulSet with the replicas it had after the setup.
func replicasOf(names ...string) map[string]int64 {
	replicas := make(map[string]int64, len(names))
	for _, name := range names {
		replicas[name] = shared.Replicas[name]
	}

	return replicas
}
