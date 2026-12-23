//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The data checks write a record into every stateful service before it is
// scaled down, and read it back after it is scaled up, so a downscale that
// loses data fails the suite even when every pod comes back healthy.

const dataTimeout = 5 * time.Minute

// marker is the value written into every service; it changes on every run so
// data left over from an earlier run cannot make a check pass.
var marker = fmt.Sprintf("e2e-%d", time.Now().Unix())

// dataProbe writes the marker into one service and checks it can be read back.
type dataProbe struct {
	operator string // matches a service in definitions_test.go
	write    func(ctx context.Context) error
	read     check
}

// dataProbes is the probes of the services that run in the test namespace.
func dataProbes() []dataProbe {
	probes := []dataProbe{
		{"rabbitmq", writeRabbitMQ, check{"RabbitMQ queue e2e-marker still holds its persistent message", readRabbitMQ}},
		{"elasticsearch", writeElasticsearch, check{"Elasticsearch document e2e-marker/1 still holds the marker", readElasticsearch}},
		{"redis", writeRedis, check{"every Redis server pod still has key e2e:marker", readRedis}},
		{"redis", nil, check{"every Redis Sentinel reports the current Redis master", sentinelsKnowMaster}},
		{"postgres", writePostgres, check{"Postgres table e2e_marker (Cluster pg) still holds the marker", readPostgres}},
		{"mongodb", writeMongo, check{"MongoDB collection e2e.marker still holds the marker", readMongo}},
	}

	return slices.DeleteFunc(probes, func(p dataProbe) bool {
		return !slices.ContainsFunc(services(), func(s service) bool { return s.operator == p.operator })
	})
}

// writeTestData writes the marker into every service. It reads everything back
// once, so a later failure means the data was lost, not that it was never there.
func writeTestData(ctx context.Context) {
	GinkgoHelper()

	for _, p := range dataProbes() {
		if p.write != nil { // the Sentinel probe only checks
			By("write test data to " + p.operator)
			// A service can report healthy just before it accepts a login. Every
			// write starts from a clean record, so it is safe to repeat.
			Eventually(ctx, p.write).WithTimeout(time.Minute).WithPolling(checkInterval).Should(Succeed())
		}
	}

	waitFor(ctx, dataTimeout, dataOf("")...)
}

// dataOf checks the marker can be read from one operator's services, or from
// every service when operator is "".
func dataOf(operator string) []checkGroup {
	var groups []checkGroup

	for _, p := range dataProbes() {
		if operator == "" || p.operator == operator {
			groups = append(groups, single(p.read))
		}
	}

	return groups
}

// podExec runs a command in a container of a pod in the test namespace and
// returns its output.
func podExec(ctx context.Context, pod, container string, command ...string) (string, error) {
	args := append([]string{"--context", k8s.context, "-n", testNamespace, "exec", pod, "-c", container, "--"}, command...)

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", maskSecrets(strings.Join(command, " ")), err, strings.TrimSpace(stderr.String()))
	}

	return strings.TrimSpace(stdout.String()), err
}

func secretValue(ctx context.Context, name, key string) (string, error) {
	secret, err := k8s.kube.CoreV1().Secrets(testNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}

	value, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("secret %s has no key %s", name, key)
	}

	rememberSecret(string(value))

	return string(value), nil
}

// Secrets read during the run, masked wherever a command is printed.
var (
	secretsMu sync.Mutex
	secrets   []string
)

func rememberSecret(value string) {
	if value == "" {
		return
	}

	secretsMu.Lock()
	defer secretsMu.Unlock()

	secrets = append(secrets, value)
}

func maskSecrets(s string) string {
	secretsMu.Lock()
	defer secretsMu.Unlock()

	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, "***")
	}

	return s
}

// readResult turns the outcome of a read into a check result.
func readResult(got string, err error) (bool, string) {
	if err != nil {
		return false, err.Error()
	}

	if got != marker {
		return false, fmt.Sprintf("%q, want %q", got, marker)
	}

	return true, fmt.Sprintf("%q", got)
}

// RabbitMQ: a durable classic queue holding one persistent message.

func rabbitAdmin(ctx context.Context, command ...string) (string, error) {
	user, err := secretValue(ctx, "rabbit-default-user", "username")
	if err != nil {
		return "", err
	}

	pass, err := secretValue(ctx, "rabbit-default-user", "password")
	if err != nil {
		return "", err
	}

	// The operator's random password can start with a dash. After "=" it isn't read as another option.
	args := append([]string{"rabbitmqadmin", "--non-interactive", "--username=" + user, "--password=" + pass}, command...)

	return podExec(ctx, "rabbit-server-0", "rabbitmq", args...)
}

func writeRabbitMQ(ctx context.Context) error {
	// Start from an empty queue. The delete fails when there is no queue yet,
	// which is fine: readRabbitMQ wants exactly one message, so a queue that
	// failed to go would still be caught.
	_, _ = rabbitAdmin(ctx, "delete", "queue", "--name", "e2e-marker")

	if _, err := rabbitAdmin(ctx, "declare", "queue", "--name", "e2e-marker", "--type", "classic", "--durable", "true"); err != nil {
		return err
	}

	_, err := rabbitAdmin(ctx, "publish", "message", "--routing-key", "e2e-marker", "--payload", marker, "--properties", `{"delivery_mode":2}`)

	return err
}

// readRabbitMQ counts the queue's messages with rabbitmqctl, which reads
// without consuming, so the message is still there for the next check.
func readRabbitMQ(ctx context.Context) (bool, string) {
	out, err := podExec(ctx, "rabbit-server-0", "rabbitmq", "rabbitmqctl", "list_queues", "-q", "--no-table-headers", "name", "messages", "durable")
	if err != nil {
		return false, err.Error()
	}

	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "e2e-marker" {
			return fields[1] == "1" && fields[2] == "true", fmt.Sprintf("messages=%s durable=%s", fields[1], fields[2])
		}
	}

	return false, "queue e2e-marker not found"
}

// Elasticsearch: one document, indexed with refresh so it is searchable at once.

func elasticCurl(ctx context.Context, method, path, body string) (string, error) {
	pass, err := secretValue(ctx, "search-es-elastic-user", "elastic")
	if err != nil {
		return "", err
	}

	args := []string{"curl", "-sk", "--fail-with-body", "-u", "elastic:" + pass, "-X", method, "https://localhost:9200" + path}
	if body != "" {
		args = append(args, "-H", "Content-Type: application/json", "-d", body)
	}

	return podExec(ctx, "search-es-default-0", "elasticsearch", args...)
}

// writeElasticsearch creates the index with no replicas before writing to it, so
// its only copy is on one node and that node's own storage has to survive.
func writeElasticsearch(ctx context.Context) error {
	// Start from a fresh index. The delete fails when there is none yet, which is fine.
	_, _ = elasticCurl(ctx, "DELETE", "/e2e-marker", "")

	if _, err := elasticCurl(ctx, "PUT", "/e2e-marker", `{"settings":{"number_of_replicas":0}}`); err != nil {
		return err
	}

	_, err := elasticCurl(ctx, "PUT", "/e2e-marker/_doc/1?refresh=true", fmt.Sprintf(`{"value":%q}`, marker))

	return err
}

func readElasticsearch(ctx context.Context) (bool, string) {
	out, err := elasticCurl(ctx, "GET", "/e2e-marker/_doc/1", "")
	if err != nil {
		return readResult("", err)
	}

	var doc struct {
		Source struct {
			Value string `json:"value"`
		} `json:"_source"`
	}

	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return false, "unreadable response: " + out
	}

	return readResult(doc.Source.Value, nil)
}

// Redis: a key written on the master and replicated to every replica. No SAVE is
// forced, so the check relies on the persistence the servers are configured with.

// redisCLI runs redis-cli in a pod. Its container is named after the service.
func redisCLI(ctx context.Context, service, pod string, command ...string) (string, error) {
	return podExec(ctx, pod, service, append([]string{"redis-cli"}, command...)...)
}

func redisMaster(ctx context.Context, replication string) (string, error) {
	for i := range active.copies {
		pod := fmt.Sprintf("%s-%d", replication, i)

		out, err := redisCLI(ctx, replication, pod, "info", "replication")
		if err == nil && strings.Contains(out, "role:master") {
			return pod, nil
		}
	}

	return "", fmt.Errorf("no %s pod reports role:master", replication)
}

func writeRedis(ctx context.Context) error {
	if _, err := redisCLI(ctx, "redis-standalone", "redis-standalone-0", "SET", "e2e:marker", marker); err != nil {
		return fmt.Errorf("redis-standalone: %w", err)
	}

	for _, replication := range redisReplications() {
		if err := writeRedisReplication(ctx, replication); err != nil {
			return fmt.Errorf("%s: %w", replication, err)
		}
	}

	return nil
}

func writeRedisReplication(ctx context.Context, replication string) error {
	master, err := redisMaster(ctx, replication)
	if err != nil {
		return err
	}

	if _, err := redisCLI(ctx, replication, master, "SET", "e2e:marker", marker); err != nil {
		return err
	}

	// Wait until every replica has the write too, so all pods hold it.
	want := itoa(active.copies - 1)

	out, err := redisCLI(ctx, replication, master, "WAIT", want, "10000")
	if err != nil {
		return err
	}

	if out != want {
		return fmt.Errorf("the write reached %s replicas, want %s", out, want)
	}

	return nil
}

func readRedis(ctx context.Context) (bool, string) {
	var seen []string

	ok := true

	readPod := func(service string, i int64) {
		pod := fmt.Sprintf("%s-%d", service, i)

		got, err := redisCLI(ctx, service, pod, "GET", "e2e:marker")
		if err != nil {
			got = err.Error()
		}

		if got != marker {
			ok = false
		}

		seen = append(seen, fmt.Sprintf("%s=%q", pod, got))
	}

	readPod("redis-standalone", 0)

	for _, replication := range redisReplications() {
		for i := range active.copies {
			readPod(replication, i)
		}
	}

	return ok, strings.Join(seen, ", ")
}

// sentinelsKnowMaster checks every Sentinel points at the pod that is the
// master now, which they must rediscover after both sides were scaled down.
func sentinelsKnowMaster(ctx context.Context) (bool, string) {
	ok, seen := sentinelKnowsMaster(ctx, "redis-replication", "redis-sentinel-sentinel", "redis-sentinel-sentinel", "myMaster")

	if active.copies > 1 {
		builtinOK, builtinSeen := sentinelKnowsMaster(ctx, "redis-builtin", "redis-builtin-s", "sentinel", "mymaster")
		ok = ok && builtinOK
		seen += "; " + builtinSeen
	}

	return ok, seen
}

func sentinelKnowsMaster(ctx context.Context, replication, app, container, group string) (bool, string) {
	master, err := redisMaster(ctx, replication)
	if err != nil {
		return false, err.Error()
	}

	pod, err := k8s.kube.CoreV1().Pods(testNamespace).Get(ctx, master, metav1.GetOptions{})
	if err != nil {
		return false, err.Error()
	}

	sentinels, err := k8s.kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + app})
	if err != nil {
		return false, err.Error()
	}

	if len(sentinels.Items) == 0 {
		return false, "no " + app + " pods"
	}

	ok := true

	var seen []string

	for _, s := range sentinels.Items {
		out, err := podExec(ctx, s.Name, container, "redis-cli", "-p", "26379", "SENTINEL", "get-master-addr-by-name", group)
		addr := strings.SplitN(out, "\n", 2)[0]

		if err != nil {
			addr = err.Error()
		}

		if addr != pod.Status.PodIP {
			ok = false
		}

		seen = append(seen, fmt.Sprintf("%s→%s", s.Name, addr))
	}

	return ok, fmt.Sprintf("master %s is %s; %s", master, pod.Status.PodIP, strings.Join(seen, ", "))
}

// Postgres: a one-row table in the postgres database.

// psql runs on the primary, since only that takes writes and any instance can become it.
func psql(ctx context.Context, sql string) (string, error) {
	cluster, err := getCR(ctx, cnpgClusterGVK, "pg")
	if err != nil {
		return "", err
	}

	primary, found, err := unstructured.NestedString(cluster.Object, "status", "currentPrimary")
	if err != nil || !found {
		return "", fmt.Errorf("Cluster pg has no status.currentPrimary: %w", errNotReady)
	}

	return podExec(ctx, primary, "postgres", "psql", "-v", "ON_ERROR_STOP=1", "-tAc", sql)
}

func writePostgres(ctx context.Context) error {
	_, err := psql(ctx, fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS e2e_marker (value text); TRUNCATE e2e_marker; INSERT INTO e2e_marker VALUES ('%s');", marker))

	return err
}

func readPostgres(ctx context.Context) (bool, string) {
	return readResult(psql(ctx, "SELECT value FROM e2e_marker;"))
}

// MongoDB: one document, written with majority and journal acknowledgement.

func mongosh(ctx context.Context, script string) (string, error) {
	pass, err := secretValue(ctx, "mongo-admin-password", "password")
	if err != nil {
		return "", err
	}

	// Only the primary takes writes, and any member can be elected. With every
	// member listed, mongosh finds the primary itself.
	hosts := make([]string, 0, active.copies)
	for i := range active.copies {
		hosts = append(hosts, fmt.Sprintf("mongo-%d.mongo-svc.%s.svc.cluster.local:27017", i, testNamespace))
	}

	uri := fmt.Sprintf("mongodb://admin:%s@%s/admin?replicaSet=mongo", pass, strings.Join(hosts, ","))

	// mongosh keeps a history folder under $HOME; the pod's HOME is not
	// writable, and the warning it prints would land in the answer.
	return podExec(ctx, "mongo-0", "mongod", "env", "HOME=/tmp", "mongosh", uri, "--quiet", "--eval", script)
}

func writeMongo(ctx context.Context) error {
	_, err := mongosh(ctx, fmt.Sprintf(
		`const c = db.getSiblingDB("e2e").marker; c.deleteMany({}); c.insertOne({value: %q}, {writeConcern: {w: "majority", j: true}})`, marker))

	return err
}

func readMongo(ctx context.Context) (bool, string) {
	return readResult(mongosh(ctx, `const d = db.getSiblingDB("e2e").marker.findOne(); print(d ? d.value : "")`))
}
