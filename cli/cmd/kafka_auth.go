package cmd

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
)

// Kafka authentication rollout. Every Kafka cluster moves through the stages
// the kafka role defines (roles/kafka/vars/main.yml) one rolling pass at a
// time: open -> listen -> switch -> enforced. The CLI reads the stage each node
// last rendered and renders the next one for the whole cluster, so two nodes
// that must talk never disagree on a listener. The last step, which closes the
// PLAINTEXT listeners, waits until every Kafka client process on every host
// runs with SASL credentials. A cluster with no formatted node yet starts
// enforced.
const (
	kafkaAuthOpen     = "open"
	kafkaAuthListen   = "listen"
	kafkaAuthSwitch   = "switch"
	kafkaAuthEnforced = "enforced"

	kafkaBrokerPrincipal      = "kafka-broker"
	kafkaControllerPrincipal  = "kafka-controller"
	kafkaMirrorMakerPrincipal = "kafka-mirrormaker"

	// kafkaAuthStagesKey holds map[string]string, Kafka cluster RegionID to
	// the stage this run renders, in a run's runtimeData.
	kafkaAuthStagesKey = "kafka_auth_stages"
)

// kafkaAuthUnresolvedStage is the stage a render without a resolved stage
// uses. It is empty, which refuses such a render, outside the package's tests
// that do not exercise authentication (TestMain).
var kafkaAuthUnresolvedStage = ""

var kafkaAuthRank = map[string]int{kafkaAuthOpen: 0, kafkaAuthListen: 1, kafkaAuthSwitch: 2, kafkaAuthEnforced: 3}

// nextKafkaAuthStage returns the stage to render for a cluster whose nodes
// last rendered observed ("" for a node not provisioned yet). It advances the
// least advanced node by one step, and to enforced only when every client
// authenticates.
func nextKafkaAuthStage(observed []string, clientsAuthenticated bool) string {
	least := ""
	for _, stage := range observed {
		if stage == "" {
			continue
		}
		if least == "" || kafkaAuthRank[stage] < kafkaAuthRank[least] {
			least = stage
		}
	}
	switch least {
	case "", kafkaAuthEnforced:
		return kafkaAuthEnforced
	case kafkaAuthOpen:
		return kafkaAuthListen
	case kafkaAuthListen:
		return kafkaAuthSwitch
	default:
		if clientsAuthenticated {
			return kafkaAuthEnforced
		}
		return kafkaAuthSwitch
	}
}

// kafkaAuthStage returns the stage this run renders for the Kafka cluster
// with regionID. A run that converges Kafka resolves it from the cluster
// first; rendering without it would guess at listeners its peers depend on.
func kafkaAuthStage(runtimeData map[string]any, regionID string) (string, error) {
	if stages, ok := runtimeData[kafkaAuthStagesKey].(map[string]string); ok {
		if stage, ok := stages[regionID]; ok {
			return stage, nil
		}
	}
	if kafkaAuthUnresolvedStage != "" {
		return kafkaAuthUnresolvedStage, nil
	}
	label := regionID
	if label == "" {
		label = "primary"
	}
	return "", fmt.Errorf("kafka %s: authentication stage not resolved from the cluster before rendering", label)
}

// setKafkaAuthStage records the stage this run renders for a cluster. It
// writes into the stage map in place: callers hold shallow copies of one
// run's runtimeData (resolvedCluster.RuntimeData, taskRuntimeData), and a
// stage a release advances in host convergence must reach the service
// upgrades that render from those copies.
func setKafkaAuthStage(runtimeData map[string]any, regionID, stage string) {
	stages, ok := runtimeData[kafkaAuthStagesKey].(map[string]string)
	if !ok {
		stages = map[string]string{}
		runtimeData[kafkaAuthStagesKey] = stages
	}
	stages[regionID] = stage
}

// currentKafkaAuthStage is the stage a cluster serves every client at: its
// least advanced node's. A cluster with no configured node is new and starts
// enforced.
func currentKafkaAuthStage(observed []string) string {
	least := ""
	for _, stage := range observed {
		if stage != "" && (least == "" || kafkaAuthRank[stage] < kafkaAuthRank[least]) {
			least = stage
		}
	}
	if least == "" {
		return kafkaAuthEnforced
	}
	return least
}

// kafkaStageListenerPorts returns the ports a Kafka broker or controller whose
// PLAINTEXT listener is port binds at stage (roles/kafka/vars/main.yml
// kafka_listeners): PLAINTEXT before enforced, SASL from listen on. A node
// that rendered no stage yet starts enforced.
func kafkaStageListenerPorts(port int, stage string) []int {
	switch stage {
	case kafkaAuthOpen:
		return []int{port}
	case kafkaAuthListen, kafkaAuthSwitch:
		return []int{port, servicedefs.KafkaSASLPort(port)}
	default:
		return []int{servicedefs.KafkaSASLPort(port)}
	}
}

var (
	observeKafkaAuthStagesFn      = observeKafkaAuthStages
	kafkaClientsUnauthenticatedFn = kafkaClientsUnauthenticated
)

// resolveKafkaAuthStages records, for every Kafka cluster runtimeData holds no
// stage for, the stage read from its nodes. With advance it records the next
// stage instead, one step per run (cluster provision); every other render
// keeps the stage the cluster serves.
func resolveKafkaAuthStages(ctx context.Context, pool *ssh.Pool, manifest *inventory.Manifest, runtimeData map[string]any, advance bool) error {
	clusters := allKafkaClusters(manifest)
	if len(clusters) == 0 {
		return nil
	}
	stages, ok := runtimeData[kafkaAuthStagesKey].(map[string]string)
	if !ok {
		stages = map[string]string{}
		runtimeData[kafkaAuthStagesKey] = stages
	}
	for i := range clusters {
		cluster := &clusters[i]
		if _, done := stages[cluster.RegionID]; done {
			continue
		}
		observed, err := observeKafkaAuthStagesFn(ctx, pool, manifest, cluster)
		if err != nil {
			return err
		}
		stage := currentKafkaAuthStage(observed)
		if advance {
			clientsAuthenticated := false
			if stage == kafkaAuthSwitch {
				pending, err := kafkaClientsUnauthenticatedFn(ctx, pool, manifest)
				if err != nil {
					return err
				}
				clientsAuthenticated = len(pending) == 0
			}
			stage = nextKafkaAuthStage(observed, clientsAuthenticated)
		}
		stages[cluster.RegionID] = stage
	}
	return nil
}

// kafkaClusterViewForTasks returns the cluster whose brokers run tasks.
func kafkaClusterViewForTasks(manifest *inventory.Manifest, brokers []*orchestrator.Task) *kafkaClusterView {
	if len(brokers) == 0 {
		return nil
	}
	clusters := allKafkaClusters(manifest)
	for i := range clusters {
		for _, broker := range clusters[i].Brokers {
			if broker.Host == brokers[0].Host {
				return &clusters[i]
			}
		}
	}
	return nil
}

// kafkaAuthSecret returns the root every Kafka SASL password derives from.
func kafkaAuthSecret(sharedEnv map[string]string) (string, error) {
	root := strings.TrimSpace(sharedEnv[credentials.KafkaSCRAMRootSecretKey])
	if err := credentials.ValidateKafkaSCRAMRootSecret(root); err != nil {
		return "", err
	}
	return root, nil
}

// kafkaGrant is what one service principal does on its Kafka cluster, from
// the services' code: the topics it writes, the topics it reads in a consumer
// group, the groups it consumes in, and the topics it reads without a group
// (the session-revocation broadcast). Mirrored copies of read topics
// (<source alias>.<topic>) are granted with them.
type kafkaGrant struct {
	Produce       []string
	Consume       []string
	Groups        []string
	GroupPrefixes []string
	Broadcast     []string
}

var kafkaServiceGrants = map[string]kafkaGrant{
	"decklog": {Produce: []string{topology.TopicAnalyticsEvents, topology.TopicServiceEvents, topology.TopicRawMistTriggers, topology.TopicDomainEvents}},
	"signalman": {
		Produce:       []string{topology.TopicDecklogDLQ},
		Consume:       []string{topology.TopicAnalyticsEvents, topology.TopicServiceEvents, topology.TopicDomainEvents},
		GroupPrefixes: []string{"signalman-"},
	},
	"periscope-ingest": {
		Produce: []string{topology.TopicDecklogDLQ},
		Consume: []string{topology.TopicAnalyticsEvents, topology.TopicServiceEvents, topology.TopicDomainEvents, topology.TopicRawMistTriggers},
		Groups:  []string{"periscope-ingest"},
	},
	"periscope-metering": {Produce: []string{topology.TopicBillingUsageReports}},
	"periscope-query":    {Broadcast: []string{topology.TopicDomainEvents}},
	"purser": {
		Consume:   []string{topology.TopicBillingUsageReports, topology.TopicDomainEvents},
		Groups:    []string{"purser-ingest"},
		Broadcast: []string{topology.TopicDomainEvents},
	},
	"bosun": {
		Produce:   []string{topology.TopicDecklogDLQ},
		Consume:   []string{topology.TopicDomainEvents},
		Groups:    []string{"bosun"},
		Broadcast: []string{topology.TopicDomainEvents},
	},
	"lookout": {
		Produce:   []string{topology.TopicLookoutIncidents},
		Consume:   []string{topology.TopicServiceEvents},
		Groups:    []string{"lookout-cluster-ownership"},
		Broadcast: []string{topology.TopicDomainEvents},
	},
	"skipper": {
		Consume:   []string{topology.TopicLookoutIncidents},
		Groups:    []string{"skipper-lookout"},
		Broadcast: []string{topology.TopicDomainEvents},
	},
	"network-observer": {
		Consume:       []string{topology.TopicAnalyticsEvents},
		GroupPrefixes: []string{"network-observer-discovery-"},
	},
	"foghorn":       {Broadcast: []string{topology.TopicDomainEvents}},
	"quartermaster": {Broadcast: []string{topology.TopicDomainEvents}},
}

// kafkaClientDeploy reports whether a deploy connects to Kafka.
func kafkaClientDeploy(deploy string) bool {
	_, ok := kafkaServiceGrants[deploy]
	return ok
}

// kafkaACLsForCluster returns the allow bindings of every service principal
// and MirrorMaker2 on one cluster, in the kafka role's kafka_acls shape.
// mirrorSources are the aliases whose topics MirrorMaker2 copies into the
// cluster.
func kafkaACLsForCluster(mirrorSources []string) []map[string]any {
	var acls []map[string]any
	add := func(principal, resourceType, name, pattern string, operations ...string) {
		for _, op := range operations {
			acls = append(acls, map[string]any{
				"principal": "User:" + principal, "resource_type": resourceType,
				"name": name, "pattern": pattern, "operation": op,
			})
		}
	}
	withMirrors := func(topics []string) []string {
		out := slices.Clone(topics)
		for _, topic := range topics {
			for _, alias := range mirrorSources {
				out = append(out, topology.MirroredTopicName(alias, topic))
			}
		}
		return out
	}
	principals := make([]string, 0, len(kafkaServiceGrants))
	for principal := range kafkaServiceGrants {
		principals = append(principals, principal)
	}
	sort.Strings(principals)
	for _, principal := range principals {
		grant := kafkaServiceGrants[principal]
		for _, topic := range grant.Produce {
			add(principal, "TOPIC", topic, "LITERAL", "WRITE", "DESCRIBE")
		}
		read := map[string]bool{}
		for _, topic := range withMirrors(append(slices.Clone(grant.Consume), grant.Broadcast...)) {
			if read[topic] {
				continue
			}
			read[topic] = true
			add(principal, "TOPIC", topic, "LITERAL", "READ", "DESCRIBE")
		}
		for _, group := range grant.Groups {
			add(principal, "GROUP", group, "LITERAL", "READ")
		}
		for _, prefix := range grant.GroupPrefixes {
			add(principal, "GROUP", prefix, "PREFIXED", "READ")
		}
	}
	// MirrorMaker2 reads every topic it may copy and their configs, and owns
	// its own internal topics, its source-prefixed copies and its worker and
	// checkpoint groups; it cannot write a platform topic.
	add(kafkaMirrorMakerPrincipal, "TOPIC", "*", "LITERAL", "READ", "DESCRIBE", "DESCRIBE_CONFIGS")
	add(kafkaMirrorMakerPrincipal, "TOPIC", "mm2-", "PREFIXED", "ALL")
	add(kafkaMirrorMakerPrincipal, "TOPIC", "heartbeats", "LITERAL", "ALL")
	for _, alias := range mirrorSources {
		add(kafkaMirrorMakerPrincipal, "TOPIC", alias+".", "PREFIXED", "ALL")
	}
	add(kafkaMirrorMakerPrincipal, "GROUP", "*", "LITERAL", "READ", "DESCRIBE")
	add(kafkaMirrorMakerPrincipal, "CLUSTER", "kafka-cluster", "LITERAL", "DESCRIBE", "DESCRIBE_CONFIGS")
	return acls
}

// kafkaSCRAMUsers returns every service principal and MirrorMaker2 with its
// derived password.
func kafkaSCRAMUsers(root string) ([]map[string]any, error) {
	principals := make([]string, 0, len(kafkaServiceGrants)+1)
	for principal := range kafkaServiceGrants {
		principals = append(principals, principal)
	}
	principals = append(principals, kafkaMirrorMakerPrincipal)
	sort.Strings(principals)
	users := make([]map[string]any, 0, len(principals))
	for _, principal := range principals {
		password, err := credentials.DeriveKafkaPassword(root, principal)
		if err != nil {
			return nil, err
		}
		users = append(users, map[string]any{"name": principal, "password": password})
	}
	return users, nil
}

// addKafkaAuthMetadata renders a kafka or kafka-controller task's
// authentication: the cluster's stage, the broker and controller-plane
// passwords and, on brokers, the service principals and their ACLs.
func addKafkaAuthMetadata(metadata map[string]any, manifest *inventory.Manifest, cluster *kafkaClusterView, runtimeData map[string]any, sharedEnv map[string]string, broker bool) error {
	stage, err := kafkaAuthStage(runtimeData, cluster.RegionID)
	if err != nil {
		return err
	}
	metadata["auth_stage"] = stage
	if stage == kafkaAuthOpen {
		return nil
	}
	root, err := kafkaAuthSecret(sharedEnv)
	if err != nil {
		return err
	}
	for key, principal := range map[string]string{"broker_password": kafkaBrokerPrincipal, "controller_password": kafkaControllerPrincipal} {
		password, deriveErr := credentials.DeriveKafkaPassword(root, principal)
		if deriveErr != nil {
			return deriveErr
		}
		metadata[key] = password
	}
	if !broker {
		return nil
	}
	users, err := kafkaSCRAMUsers(root)
	if err != nil {
		return err
	}
	metadata["scram_users"] = users
	metadata["acls"] = kafkaACLsForCluster(mirroredSourceAliases(manifest, kafkaClusterAlias(manifest, cluster)))
	return nil
}

// kafkaClientAuthEnv returns the SASL identity and broker list a service
// task renders: its principal is its deploy, its password derives from the
// root, and the brokers are dialed on their SASL listener. A cluster still
// open keeps PLAINTEXT, which the stage only allows before any SASL listener
// exists.
func kafkaClientAuthEnv(deploy string, cluster *kafkaClusterView, runtimeData map[string]any, sharedEnv map[string]string) (map[string]string, error) {
	if !kafkaClientDeploy(deploy) || cluster == nil {
		return nil, nil
	}
	stage, err := kafkaAuthStage(runtimeData, cluster.RegionID)
	if err != nil {
		return nil, err
	}
	if stage == kafkaAuthOpen {
		return nil, nil
	}
	root, err := kafkaAuthSecret(sharedEnv)
	if err != nil {
		return nil, err
	}
	password, err := credentials.DeriveKafkaPassword(root, deploy)
	if err != nil {
		return nil, err
	}
	return map[string]string{"KAFKA_SASL_USERNAME": deploy, "KAFKA_SASL_PASSWORD": password}, nil
}

// The properties files the kafka role renders for a broker (or a combined
// node) and for a dedicated controller; each records the authentication stage
// it was rendered at.
const (
	kafkaBrokerPropertiesPath     = "/opt/kafka/config/frameworks-kafka.properties"
	kafkaControllerPropertiesPath = "/opt/kafka/config/frameworks-kafka-controller.properties"
)

// kafkaObservedStageScript prints "<file> <stage>" for each Kafka properties
// file on the host; a file without the stage marker predates authentication.
const kafkaObservedStageScript = `for f in /opt/kafka/config/frameworks-kafka.properties /opt/kafka/config/frameworks-kafka-controller.properties; do
  [ -e "$f" ] || continue
  if [ "$(id -u)" = 0 ]; then s=$(sed -n 's/^# frameworks-kafka-auth-stage=//p' "$f"); else s=$(sudo -n sed -n 's/^# frameworks-kafka-auth-stage=//p' "$f"); fi
  echo "$f ${s:-open}"
done`

// observeKafkaAuthStages reads the stage every node of the cluster last
// rendered; a node whose unit was never configured reads "".
func observeKafkaAuthStages(ctx context.Context, pool *ssh.Pool, manifest *inventory.Manifest, cluster *kafkaClusterView) ([]string, error) {
	type node struct {
		host string
		file string
	}
	var nodes []node
	for _, c := range cluster.Controllers {
		nodes = append(nodes, node{c.Host, kafkaControllerPropertiesPath})
	}
	for _, b := range cluster.Brokers {
		nodes = append(nodes, node{b.Host, kafkaBrokerPropertiesPath})
	}
	perHost := map[string]map[string]string{}
	stages := make([]string, 0, len(nodes))
	for _, n := range nodes {
		files, ok := perHost[n.host]
		if !ok {
			host, found := manifest.GetHost(n.host)
			if !found {
				return nil, fmt.Errorf("kafka host %s not found in manifest", n.host)
			}
			result, err := pool.Run(ctx, sshConfigFor(host), kafkaObservedStageScript)
			if err != nil {
				return nil, fmt.Errorf("read kafka authentication stage on %s: %w", n.host, err)
			}
			files = parseKafkaObservedStages(result.Stdout)
			perHost[n.host] = files
		}
		stages = append(stages, files[n.file])
	}
	return stages, nil
}

func parseKafkaObservedStages(out string) map[string]string {
	files := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			if _, ok := kafkaAuthRank[fields[1]]; ok {
				files[fields[0]] = fields[1]
			}
		}
	}
	return files
}

// kafkaClientAuthScript prints "unauthenticated" when the service's running
// process (systemd unit or container) carries no Kafka SASL username, and
// "absent" when it does not run on the host.
const kafkaClientAuthScript = `svc=%s
run() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo -n "$@"; fi; }
pid=$(systemctl show -p MainPID --value "frameworks-$svc" 2>/dev/null || true)
if [ -n "$pid" ] && [ "$pid" != 0 ]; then
  run cat "/proc/$pid/environ" | tr '\0' '\n' | grep -q '^KAFKA_SASL_USERNAME=.' && echo authenticated || echo unauthenticated
  exit 0
fi
for c in "frameworks-$svc" "$svc"; do
  env=$(run docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$c" 2>/dev/null) || continue
  printf '%%s\n' "$env" | grep -q '^KAFKA_SASL_USERNAME=.' && echo authenticated || echo unauthenticated
  exit 0
done
echo absent`

// kafkaClientsUnauthenticated lists every Kafka client process, on every
// host of the manifest, that does not run with SASL credentials. It is
// cluster-independent on purpose: closing a cluster's PLAINTEXT listener
// waits for all of them.
func kafkaClientsUnauthenticated(ctx context.Context, pool *ssh.Pool, manifest *inventory.Manifest) ([]string, error) {
	names := make([]string, 0, len(manifest.Services))
	for name := range manifest.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	var pending []string
	for _, name := range names {
		svc := manifest.Services[name]
		if !svc.Enabled {
			continue
		}
		deploy := releaseDeployName(manifest, name)
		if !kafkaClientDeploy(deploy) {
			continue
		}
		hosts, _ := resolveUpgradeHosts(manifest, name)
		for _, host := range hosts {
			result, err := pool.Run(ctx, sshConfigFor(host), fmt.Sprintf(kafkaClientAuthScript, ssh.ShellQuote(deploy)))
			if err != nil {
				return nil, fmt.Errorf("read %s's Kafka credentials on %s: %w", name, host.Name, err)
			}
			if strings.TrimSpace(result.Stdout) == "unauthenticated" {
				pending = append(pending, name+"@"+host.Name)
			}
		}
	}
	if mm := manifest.Infrastructure.Kafka; mm != nil && mm.MirrorMaker != nil && mm.MirrorMaker.Enabled {
		for _, hostName := range orchestrator.KafkaMirrorMakerHosts(manifest) {
			host, ok := manifest.GetHost(hostName)
			if !ok {
				continue
			}
			result, err := pool.Run(ctx, sshConfigFor(host), kafkaMirrorMakerAuthScript)
			if err != nil {
				return nil, fmt.Errorf("read kafka-mirrormaker's Kafka credentials on %s: %w", hostName, err)
			}
			if strings.TrimSpace(result.Stdout) == "unauthenticated" {
				pending = append(pending, "kafka-mirrormaker@"+hostName)
			}
		}
	}
	return pending, nil
}

// kafkaMirrorMakerAuthScript reports whether the MirrorMaker2 worker's config
// authenticates to every cluster it names.
const kafkaMirrorMakerAuthScript = `f=/opt/kafka/mm2.properties
run() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo -n "$@"; fi; }
run test -e "$f" || { echo absent; exit 0; }
clusters=$(run sed -n 's/^clusters *= *//p' "$f" | tr ',' ' ')
for c in $clusters; do
  run grep -q "^$c.security.protocol *= *SASL_PLAINTEXT" "$f" || { echo unauthenticated; exit 0; }
done
echo authenticated`

// kafkaSASLBootstrap moves every "host:port" of a broker list to the broker's
// SASL listener.
func kafkaSASLBootstrap(list string) string {
	parts := strings.Split(list, ",")
	for i, part := range parts {
		host, port, err := net.SplitHostPort(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(port)
		if err != nil {
			continue
		}
		parts[i] = net.JoinHostPort(host, strconv.Itoa(servicedefs.KafkaSASLPort(n)))
	}
	return strings.Join(parts, ",")
}

// addKafkaMirrorMakerAuth authenticates the MirrorMaker2 worker to each
// cluster it names that already serves SASL.
func addKafkaMirrorMakerAuth(metadata map[string]any, runtimeData map[string]any, sharedEnv map[string]string) error {
	clusters := []map[string]any{}
	if target, ok := metadata["target"].(map[string]any); ok {
		clusters = append(clusters, target)
	}
	if sources, ok := metadata["sources"].([]map[string]any); ok {
		clusters = append(clusters, sources...)
	}
	var password string
	for _, cluster := range clusters {
		regionID, _ := cluster["region_id"].(string) //nolint:errcheck // addKafkaMirrorMakerLinkMetadata sets it; an absent one names the primary cluster
		stage, err := kafkaAuthStage(runtimeData, regionID)
		if err != nil {
			return err
		}
		if stage == kafkaAuthOpen {
			continue
		}
		if password == "" {
			root, err := kafkaAuthSecret(sharedEnv)
			if err != nil {
				return err
			}
			if password, err = credentials.DeriveKafkaPassword(root, kafkaMirrorMakerPrincipal); err != nil {
				return err
			}
		}
		if servers, ok := cluster["bootstrap_servers"].(string); ok {
			cluster["bootstrap_servers"] = kafkaSASLBootstrap(servers)
		}
		cluster["sasl_username"] = kafkaMirrorMakerPrincipal
		cluster["sasl_password"] = password
	}
	return nil
}

// resolveKafkaAuthStagesOverSSH is resolveKafkaAuthStages, without advancing,
// for a command that holds no SSH pool of its own.
func resolveKafkaAuthStagesOverSSH(ctx context.Context, manifest *inventory.Manifest, runtimeData map[string]any, sshKey string) error {
	if len(allKafkaClusters(manifest)) == 0 {
		return nil
	}
	pool := ssh.NewPool(30*time.Second, sshKey)
	defer pool.Close()
	return resolveKafkaAuthStages(ctx, pool, manifest, runtimeData, false)
}

// kafkaAuthRendered reports whether rendering a task of taskType reads its
// Kafka cluster's authentication stage.
func kafkaAuthRendered(taskType string) bool {
	switch taskType {
	case "kafka", "kafka-controller", "kafka-mirrormaker":
		return true
	}
	return kafkaClientDeploy(taskType)
}
