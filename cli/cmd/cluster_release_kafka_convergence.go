package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/orchestrator"
)

// Release Kafka convergence applies the kafka role to every controller and
// broker of each Kafka cluster, one host at a time: controllers first, then
// brokers. Before a host changes and again before the next one starts, the
// cluster must have a quorum leader with every controller caught up and no
// under-replicated or unavailable partition, read through a broker of the
// same cluster. Before the change, problems the changing host alone accounts
// for do not hold it back (convergeGated).

// kafkaQuorumMaxLag is how many metadata records a controller may trail the
// quorum leader and still count as caught up; an idle quorum appends a few
// records a second, and a restarted controller trails by thousands.
const kafkaQuorumMaxLag = 100

var defaultKafkaGateTiming = serviceGateTiming{Timeout: 15 * time.Minute, Interval: 5 * time.Second}

// kafkaQuorumVoter is one controller row of kafka-metadata-quorum describe
// --replication.
type kafkaQuorumVoter struct {
	NodeID int
	Lag    int64
	Status string
}

// kafkaPartition is one partition line of kafka-topics --describe: its
// "topic/partition" label and the broker ids of its replicas and of its
// in-sync replicas. Replicas or ISR stay empty when the line did not carry
// them.
type kafkaPartition struct {
	Label    string
	Replicas []int
	ISR      []int
}

// kafkaReleaseHealth is what a broker reports about its cluster.
type kafkaReleaseHealth struct {
	Voters          []kafkaQuorumVoter
	UnderReplicated []kafkaPartition
	Unavailable     []kafkaPartition
}

// kafkaNodeHosts maps the node ids of one Kafka cluster to the hosts that run
// them, from the manifest.
type kafkaNodeHosts struct {
	Controllers map[int]string
	Brokers     map[int]string
}

func kafkaNodeHostsFor(view *kafkaClusterView) kafkaNodeHosts {
	nodes := kafkaNodeHosts{Controllers: map[int]string{}, Brokers: map[int]string{}}
	for _, controller := range view.Controllers {
		nodes.Controllers[controller.ID] = controller.Host
	}
	for _, broker := range view.Brokers {
		nodes.Brokers[broker.ID] = broker.Host
	}
	return nodes
}

// soleKafkaHost returns the one host every id runs on, or "" when ids is
// empty, spans hosts, or names an id hosts does not map.
func soleKafkaHost(ids []int, hosts map[int]string) string {
	sole := ""
	for _, id := range ids {
		host, ok := hosts[id]
		if !ok || (sole != "" && host != sole) {
			return ""
		}
		sole = host
	}
	return sole
}

// problems names what keeps the cluster from being healthy. A problem is
// attributed to a host when that host alone accounts for it: a lagging or
// absent controller, a quorum without a leader whose controllers all run on
// one host, a partition whose only out-of-sync replicas run on one host, and an
// unavailable partition whose every replica runs on one host.
func (h kafkaReleaseHealth) problems(nodes kafkaNodeHosts) []serviceProblem {
	var problems []serviceProblem
	leaders := 0
	voting := map[int]bool{}
	for _, voter := range h.Voters {
		voting[voter.NodeID] = true
		if voter.Status == "Leader" {
			leaders++
		}
		if voter.Lag > kafkaQuorumMaxLag {
			problems = append(problems, serviceProblem{
				Host:   nodes.Controllers[voter.NodeID],
				Detail: fmt.Sprintf("controller %d trails the quorum leader by %d records", voter.NodeID, voter.Lag),
			})
		}
	}
	if leaders != 1 {
		problems = append(problems, serviceProblem{
			Host:   soleKafkaHost(slices.Collect(maps.Keys(nodes.Controllers)), nodes.Controllers),
			Detail: fmt.Sprintf("%d controller quorum leader(s)", leaders),
		})
	}
	for _, id := range slices.Sorted(maps.Keys(nodes.Controllers)) {
		if !voting[id] {
			problems = append(problems, serviceProblem{
				Host:   nodes.Controllers[id],
				Detail: fmt.Sprintf("controller %d on %s is not in the quorum (%d of %d controllers are)", id, nodes.Controllers[id], len(h.Voters), len(nodes.Controllers)),
			})
		}
	}
	problems = append(problems, kafkaPartitionProblems("under-replicated", "out of sync only on", h.UnderReplicated, nodes.Brokers, func(p kafkaPartition) []int {
		var missing []int
		for _, id := range p.Replicas {
			if !slices.Contains(p.ISR, id) {
				missing = append(missing, id)
			}
		}
		return missing
	})...)
	problems = append(problems, kafkaPartitionProblems("unavailable", "replicated only on", h.Unavailable, nodes.Brokers, func(p kafkaPartition) []int {
		return p.Replicas
	})...)
	return problems
}

// kafkaPartitionProblems reports partitions as one problem per host that alone
// accounts for them, through the broker ids culprits returns, and one for the
// rest.
func kafkaPartitionProblems(kind, onHost string, partitions []kafkaPartition, brokers map[int]string, culprits func(kafkaPartition) []int) []serviceProblem {
	var hosts []string
	labels := map[string][]string{}
	for _, partition := range partitions {
		host := soleKafkaHost(culprits(partition), brokers)
		if _, ok := labels[host]; !ok {
			hosts = append(hosts, host)
		}
		labels[host] = append(labels[host], partition.Label)
	}
	problems := make([]serviceProblem, 0, len(hosts))
	for _, host := range hosts {
		detail := fmt.Sprintf("%d %s partition(s) (%s)", len(labels[host]), kind, firstFew(labels[host]))
		if host != "" {
			detail += fmt.Sprintf(", %s %s", onHost, host)
		}
		problems = append(problems, serviceProblem{Host: host, Detail: detail})
	}
	return problems
}

func firstFew(items []string) string {
	if len(items) <= 3 {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:3], ", ") + ", ..."
}

// kafkaReleaseOps reads a Kafka cluster's health through one of its brokers
// and the authentication stage each of its nodes last rendered.
type kafkaReleaseOps interface {
	Health(ctx context.Context, broker *orchestrator.Task) (kafkaReleaseHealth, error)
	AuthStages(ctx context.Context, cluster *kafkaClusterView) ([]string, error)
}

// kafkaConvergenceCluster is one Kafka cluster's tasks.
type kafkaConvergenceCluster struct {
	Label       string
	Controllers []*orchestrator.Task
	Brokers     []*orchestrator.Task
}

func kafkaConvergenceClusters(tasks []*orchestrator.Task) []kafkaConvergenceCluster {
	var clusters []kafkaConvergenceCluster
	index := map[string]int{}
	for _, task := range tasks {
		i, ok := index[task.ClusterID]
		if !ok {
			i = len(clusters)
			index[task.ClusterID] = i
			label := task.ClusterID
			if label == "" {
				label = "primary"
			}
			clusters = append(clusters, kafkaConvergenceCluster{Label: label})
		}
		if task.Type == "kafka-controller" {
			clusters[i].Controllers = append(clusters[i].Controllers, task)
		} else {
			clusters[i].Brokers = append(clusters[i].Brokers, task)
		}
	}
	return clusters
}

func describeKafkaConvergence(out io.Writer, tasks []*orchestrator.Task) {
	for _, cluster := range kafkaConvergenceClusters(tasks) {
		fmt.Fprintf(out, "     · Kafka %s, one host at a time, each gated on a quorum leader with every controller caught up and no under-replicated or unavailable partition: controllers %s, then brokers %s\n",
			cluster.Label, strings.Join(taskHosts(cluster.Controllers), " -> "), strings.Join(taskHosts(cluster.Brokers), " -> "))
	}
}

func runKafkaConvergence(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error {
	out := c.cmd.OutOrStdout()
	clusters := kafkaConvergenceClusters(tasks)
	c.kafkaTasks = tasks
	for i, cluster := range clusters {
		fmt.Fprintf(out, "\nKafka %s (%d/%d)\n", cluster.Label, i+1, len(clusters))
		if len(cluster.Brokers) == 0 {
			return fmt.Errorf("kafka %s has no broker to read its health through", cluster.Label)
		}
		view := kafkaClusterViewForTasks(c.manifest, cluster.Brokers)
		if view == nil {
			return fmt.Errorf("kafka %s: no manifest cluster runs broker %s", cluster.Label, cluster.Brokers[0].Host)
		}
		observed, err := c.kafkaOps().AuthStages(ctx, view)
		if err != nil {
			return fmt.Errorf("kafka %s: %w", cluster.Label, err)
		}
		// Every pass moves the whole cluster one authentication stage, up to
		// the one where services can switch to SASL; closing PLAINTEXT waits
		// for them (retireKafkaPlaintext).
		current := currentKafkaAuthStage(observed)
		for {
			next := nextKafkaAuthStage(observed, false)
			setKafkaAuthStage(c.runtimeData, view.RegionID, next)
			if next != current {
				fmt.Fprintf(out, "  authentication %s -> %s\n", current, next)
			}
			if err := c.rollKafkaCluster(ctx, cluster, dryRun); err != nil {
				return err
			}
			if next != kafkaAuthListen {
				break
			}
			observed = slices.Repeat([]string{next}, len(observed))
			current = next
		}
	}
	return nil
}

// rollKafkaCluster applies the kafka role to the cluster's controllers, then
// its brokers, one host at a time, each gated on the cluster's health.
func (c *releaseHostConvergence) rollKafkaCluster(ctx context.Context, cluster kafkaConvergenceCluster, dryRun bool) error {
	out := c.cmd.OutOrStdout()
	ops := c.kafkaOps()
	timing := c.serviceTiming(defaultKafkaGateTiming)
	view := kafkaClusterViewForTasks(c.manifest, cluster.Brokers)
	if view == nil {
		return fmt.Errorf("kafka %s: no manifest cluster runs its brokers", cluster.Label)
	}
	nodes := kafkaNodeHostsFor(view)
	if err := c.refreshSurvey(ctx, nil, append(slices.Clone(cluster.Controllers), cluster.Brokers...), dryRun); err != nil {
		return err
	}
	for _, task := range append(slices.Clone(cluster.Controllers), cluster.Brokers...) {
		role := "broker"
		if task.Type == "kafka-controller" {
			role = "controller"
		}
		fmt.Fprintf(out, "  %s on %s\n", role, task.Host)
		gate := func() []serviceProblem { return kafkaClusterProblems(ctx, ops, cluster, nodes, task) }
		if err := c.convergeGated(ctx, task, dryRun, out, timing, "Kafka "+cluster.Label, gate); err != nil {
			return fmt.Errorf("%s on %s: %w", role, task.Host, err)
		}
	}
	return nil
}

// retireKafkaPlaintext closes the PLAINTEXT listeners of every cluster the
// release left at the switch stage, once every Kafka client process on every
// host runs with SASL credentials. It runs after the service upgrades, which
// move the services to SASL; a client still on PLAINTEXT keeps the listeners
// open and is named, and the next release apply retries.
func (c *releaseHostConvergence) retireKafkaPlaintext(ctx context.Context, dryRun bool) error {
	if len(c.kafkaTasks) == 0 {
		return nil
	}
	out := c.cmd.OutOrStdout()
	for _, cluster := range kafkaConvergenceClusters(c.kafkaTasks) {
		view := kafkaClusterViewForTasks(c.manifest, cluster.Brokers)
		if view == nil {
			continue
		}
		stage, err := kafkaAuthStage(c.runtimeData, view.RegionID)
		if err != nil || stage != kafkaAuthSwitch {
			continue
		}
		fmt.Fprintf(out, "\nKafka %s: closing the PLAINTEXT listeners\n", cluster.Label)
		if dryRun {
			fmt.Fprintln(out, "    [DRY-RUN] would close them once every Kafka client runs with SASL credentials")
			continue
		}
		pending, err := kafkaClientsUnauthenticatedFn(ctx, c.pool, c.manifest)
		if err != nil {
			return fmt.Errorf("kafka %s: %w", cluster.Label, err)
		}
		if len(pending) > 0 {
			ux.Warn(out, fmt.Sprintf("Kafka %s keeps its PLAINTEXT listeners: %d client(s) still connect without SASL (%s); rerun release apply once they run this release", cluster.Label, len(pending), firstFew(pending)))
			continue
		}
		setKafkaAuthStage(c.runtimeData, view.RegionID, kafkaAuthEnforced)
		if err := c.rollKafkaCluster(ctx, cluster, dryRun); err != nil {
			return fmt.Errorf("kafka %s: %w", cluster.Label, err)
		}
	}
	return nil
}

// kafkaClusterProblems reads the cluster's health through its first broker
// that answers, preferring brokers other than target, which may be down. When
// no broker answers, each broker's failure is attributed to its host.
func kafkaClusterProblems(ctx context.Context, ops kafkaReleaseOps, cluster kafkaConvergenceCluster, nodes kafkaNodeHosts, target *orchestrator.Task) []serviceProblem {
	observers := make([]*orchestrator.Task, 0, len(cluster.Brokers))
	for _, broker := range cluster.Brokers {
		if broker.Host != target.Host {
			observers = append(observers, broker)
		}
	}
	for _, broker := range cluster.Brokers {
		if broker.Host == target.Host {
			observers = append(observers, broker)
		}
	}
	problems := make([]serviceProblem, 0, len(observers))
	for _, broker := range observers {
		health, err := ops.Health(ctx, broker)
		if err != nil {
			problems = append(problems, serviceProblem{Host: broker.Host, Detail: fmt.Sprintf("no broker answered (%s: %v)", broker.Host, err)})
			continue
		}
		return health.problems(nodes)
	}
	return problems
}

func (c *releaseHostConvergence) kafkaOps() kafkaReleaseOps {
	if c.serviceOps != nil && c.serviceOps.kafka != nil {
		return c.serviceOps.kafka
	}
	return sshKafkaReleaseOps{c: c}
}

// sshKafkaReleaseOps runs the Kafka admin tools on a broker host against its
// local listener, the way the kafka role's validate and init tasks do.
type sshKafkaReleaseOps struct {
	c *releaseHostConvergence
}

const kafkaReleaseHealthScript = `set -u
bin=/opt/kafka/bin
export KAFKA_HEAP_OPTS="-Xms64m -Xmx256m" KAFKA_JMX_OPTS="-Djava.awt.headless=true" JMX_PORT=
%s
echo "== quorum"
$s "$bin/kafka-metadata-quorum.sh" --bootstrap-server "$b" $a describe --replication || exit 1
echo "== under-replicated"
$s "$bin/kafka-topics.sh" --bootstrap-server "$b" $a --describe --under-replicated-partitions || exit 1
echo "== unavailable"
$s "$bin/kafka-topics.sh" --bootstrap-server "$b" $a --describe --unavailable-partitions || exit 1
`

func (o sshKafkaReleaseOps) AuthStages(ctx context.Context, cluster *kafkaClusterView) ([]string, error) {
	return observeKafkaAuthStages(ctx, o.c.pool, o.c.manifest, cluster)
}

func (o sshKafkaReleaseOps) Health(ctx context.Context, broker *orchestrator.Task) (kafkaReleaseHealth, error) {
	host, ok := o.c.manifest.GetHost(broker.Host)
	if !ok {
		return kafkaReleaseHealth{}, fmt.Errorf("host %s not found in manifest", broker.Host)
	}
	config, err := buildTaskConfig(broker, o.c.manifest, o.c.runtimeData, false, o.c.manifestDir, o.c.sharedEnv, o.c.clusterEnvs, o.c.releaseRepos)
	if err != nil {
		return kafkaReleaseHealth{}, err
	}
	port := config.Port
	if port == 0 {
		port = 9092
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	result, err := o.c.pool.Run(probeCtx, sshConfigFor(host), fmt.Sprintf(kafkaReleaseHealthScript, kafkaAdminPrelude(kafkaLocalBootstrap(host, port))))
	if err != nil {
		return kafkaReleaseHealth{}, err
	}
	return parseKafkaReleaseHealth(result.Stdout)
}

// parseKafkaReleaseHealth reads the sections kafkaReleaseHealthScript prints:
// the quorum replication table, then the partition lines of each
// kafka-topics listing.
func parseKafkaReleaseHealth(out string) (kafkaReleaseHealth, error) {
	var health kafkaReleaseHealth
	section := ""
	var header []string
	sawQuorum := false
	for line := range strings.SplitSeq(strings.ReplaceAll(out, "\r", ""), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "== ") {
			section = strings.TrimPrefix(trimmed, "== ")
			continue
		}
		if trimmed == "" {
			continue
		}
		switch section {
		case "quorum":
			fields := strings.Fields(trimmed)
			if len(fields) > 0 && fields[0] == "NodeId" {
				header = fields
				sawQuorum = true
				continue
			}
			if header == nil || len(fields) != len(header) {
				continue
			}
			row := map[string]string{}
			for i, name := range header {
				row[name] = fields[i]
			}
			if row["Status"] != "Leader" && row["Status"] != "Follower" {
				continue
			}
			nodeID, err := strconv.Atoi(row["NodeId"])
			if err != nil {
				return kafkaReleaseHealth{}, fmt.Errorf("quorum row %q: %w", trimmed, err)
			}
			lag, err := strconv.ParseInt(row["Lag"], 10, 64)
			if err != nil {
				return kafkaReleaseHealth{}, fmt.Errorf("quorum row %q: %w", trimmed, err)
			}
			health.Voters = append(health.Voters, kafkaQuorumVoter{NodeID: nodeID, Lag: lag, Status: row["Status"]})
		case "under-replicated", "unavailable":
			partition, ok := parseKafkaPartition(trimmed)
			if !ok {
				continue
			}
			if section == "under-replicated" {
				health.UnderReplicated = append(health.UnderReplicated, partition)
			} else {
				health.Unavailable = append(health.Unavailable, partition)
			}
		}
	}
	if !sawQuorum {
		return kafkaReleaseHealth{}, fmt.Errorf("no controller quorum table in %q", strings.TrimSpace(out))
	}
	return health, nil
}

// parseKafkaPartition reads a kafka-topics --describe partition line. A
// replica list that does not parse is left empty, so the partition is
// attributed to no host.
func parseKafkaPartition(line string) (kafkaPartition, bool) {
	fields := strings.Fields(line)
	topic, partition := "", ""
	var replicas, isr []int
	for i := 0; i+1 < len(fields); i++ {
		switch fields[i] {
		case "Topic:":
			topic = fields[i+1]
		case "Partition:":
			partition = fields[i+1]
		case "Replicas:":
			replicas = parseKafkaBrokerIDs(fields[i+1])
		case "Isr:":
			isr = parseKafkaBrokerIDs(fields[i+1])
		}
	}
	if topic == "" || partition == "" {
		return kafkaPartition{}, false
	}
	return kafkaPartition{Label: topic + "/" + partition, Replicas: replicas, ISR: isr}, true
}

// parseKafkaBrokerIDs reads a comma-separated broker id list, or nil when
// value is not one (an empty list is followed directly by the next label).
func parseKafkaBrokerIDs(value string) []int {
	var ids []int
	for part := range strings.SplitSeq(value, ",") {
		id, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		ids = append(ids, id)
	}
	return ids
}
