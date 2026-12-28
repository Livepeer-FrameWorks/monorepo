package inventory

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	fwsops "frameworks/cli/pkg/sops"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"gopkg.in/yaml.v3"
)

func isClusterScopedBunnyDeploy(serviceName, deployName string) bool {
	serviceType := strings.TrimSpace(serviceName)
	if pkgdns.ProviderForServiceType(serviceType) != pkgdns.ProviderBunny && strings.TrimSpace(deployName) != "" {
		serviceType = strings.TrimSpace(deployName)
	}
	return pkgdns.ProviderForServiceType(serviceType) == pkgdns.ProviderBunny &&
		pkgdns.IsClusterScopedServiceType(serviceType)
}

// strictUnmarshal rejects any YAML field that isn't declared on the target
// struct. This enforces the schema at parse time — removed fields (ssh_key,
// etc.) and typos fail loudly rather than being silently dropped.
func strictUnmarshal(data []byte, into any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(into)
}

// ParseManifest parses a cluster manifest from raw YAML bytes without validation.
// Use this when you need the parsed structure (e.g. to inspect HostsFile or EnvFiles)
// before full validation.
func ParseManifest(data []byte) (*Manifest, error) {
	var manifest Manifest
	if err := strictUnmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse manifest YAML: %w", err)
	}
	for name, host := range manifest.Hosts {
		host.Name = name
		manifest.Hosts[name] = host
	}
	return &manifest, nil
}

// validateRegistryOwnerFile prevents sibling GitOps manifests from reconciling
// each other's complete registry inventory. It reads no host or secret files.
func validateRegistryOwnerFile(path, owner string) error {
	if owner == "" || filepath.Base(path) != "cluster.yaml" {
		return nil
	}
	if owner != strings.TrimSpace(owner) {
		return fmt.Errorf("registry_owner must not contain surrounding whitespace")
	}
	current, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(current)), "*", "cluster.yaml"))
	if err != nil {
		return err
	}
	for _, other := range files {
		if filepath.Clean(other) == filepath.Clean(current) {
			continue
		}
		data, err := os.ReadFile(other)
		if err != nil {
			return fmt.Errorf("read registry owner in %s: %w", other, err)
		}
		var header struct {
			RegistryOwner string `yaml:"registry_owner"`
		}
		if err := yaml.Unmarshal(data, &header); err != nil {
			return fmt.Errorf("read registry owner in %s: %w", other, err)
		}
		if strings.TrimSpace(header.RegistryOwner) == owner {
			return fmt.Errorf("registry_owner %q is also used by %s; each manifest requires its own owner", owner, other)
		}
	}
	return nil
}

// Load reads and parses a cluster manifest file
func Load(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest file: %w", err)
	}

	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}

	if err := validateRegistryOwnerFile(path, manifest.RegistryOwner); err != nil {
		return nil, err
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}

	return manifest, nil
}

// LoadFromBytes parses and validates a cluster manifest from raw YAML bytes.
func LoadFromBytes(data []byte) (*Manifest, error) {
	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}
	return manifest, nil
}

// LoadWithHosts reads a manifest, merges host inventory from hosts_file if set,
// and validates the fully-resolved result. For manifests without hosts_file,
// this behaves identically to Load.
func LoadWithHosts(path, ageKeyFile string) (*Manifest, error) {
	return loadWithHosts(path, "", ageKeyFile, true)
}

// LoadWithHostsNoValidate reads a manifest and merges host inventory without
// running full manifest validation. Use for GitOps editing flows that populate
// fields required by validation.
func LoadWithHostsNoValidate(path, ageKeyFile string) (*Manifest, error) {
	return loadWithHosts(path, "", ageKeyFile, false)
}

// LoadWithHostsFileNoValidate reads a manifest, merges host inventory from the
// provided path, and skips full validation. It is used by mesh mutation flows
// where --hosts-file may intentionally override the manifest's hosts_file.
func LoadWithHostsFileNoValidate(path, hostsPath, ageKeyFile string) (*Manifest, error) {
	return loadWithHosts(path, hostsPath, ageKeyFile, false)
}

func loadWithHosts(path, explicitHostsPath, ageKeyFile string, validate bool) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest file: %w", err)
	}

	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}

	if validate {
		if err := validateRegistryOwnerFile(path, manifest.RegistryOwner); err != nil {
			return nil, err
		}
	}

	// An explicitly-provided hostsPath is used verbatim — it is already
	// CWD-relative or absolute (callers like `mesh wg` pre-resolve it). Only the
	// manifest's own hosts_file field is relative to the manifest's directory;
	// re-joining an explicit path double-resolves it (clusters/x/clusters/x/...).
	hostsPath := explicitHostsPath
	if hostsPath == "" && manifest.HostsFile != "" {
		hostsPath = manifest.HostsFile
		if !filepath.IsAbs(hostsPath) {
			hostsPath = filepath.Join(filepath.Dir(path), hostsPath)
		}
	}
	if hostsPath != "" {
		inv, err := LoadHostInventory(hostsPath, ageKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load host inventory: %w", err)
		}
		if err := manifest.MergeHostInventory(inv); err != nil {
			return nil, fmt.Errorf("merge host inventory: %w", err)
		}
	}

	if validate {
		if err := manifest.Validate(); err != nil {
			return nil, fmt.Errorf("invalid manifest: %w", err)
		}
	}

	return manifest, nil
}

// LoadHostInventory reads and decrypts a SOPS-encrypted host inventory YAML file.
func LoadHostInventory(path, ageKeyFile string) (*HostInventory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read host inventory: %w", err)
	}

	if fwsops.IsEncrypted(data) {
		data, err = fwsops.DecryptData(data, "yaml", ageKeyFile)
		if err != nil {
			return nil, fmt.Errorf("decrypt host inventory: %w", err)
		}
	}

	var inv HostInventory
	if err := strictUnmarshal(data, &inv); err != nil {
		return nil, fmt.Errorf("failed to parse host inventory YAML: %w", err)
	}
	return &inv, nil
}

// MergeHostInventory populates connection and WireGuard identity fields on
// manifest hosts from the given host inventory. Covers both the SOPS-managed
// key path (`wireguard_private_key`) and the adopted-local preserve-key
// path (`wireguard_private_key_file` + `wireguard_private_key_managed`).
func (m *Manifest) MergeHostInventory(inv *HostInventory) error {
	for name, host := range m.Hosts {
		conn, ok := inv.Hosts[name]
		if !ok {
			return fmt.Errorf("host '%s' not found in host inventory", name)
		}
		host.Name = name
		host.ExternalIP = conn.ExternalIP
		if conn.User != "" {
			host.User = conn.User
		}
		if conn.WireguardPrivateKey != "" {
			host.WireguardPrivateKey = conn.WireguardPrivateKey
		}
		if conn.WireguardPrivateKeyFile != "" {
			host.WireguardPrivateKeyFile = conn.WireguardPrivateKeyFile
		}
		if conn.WireguardPrivateKeyManaged != nil {
			managed := *conn.WireguardPrivateKeyManaged
			host.WireguardPrivateKeyManaged = &managed
		}
		m.Hosts[name] = host
	}
	return nil
}

// MergeEdgeHosts populates SSH targets and external IPs on edge nodes from the
// host inventory. Composes user@external_ip into EdgeNode.SSH and stamps
// EdgeNode.ExternalIP so registration call sites can use the canonical IP
// directly instead of round-tripping via a remote ifconfig.me probe.
func (m *EdgeManifest) MergeEdgeHosts(inv *HostInventory) error {
	for i, node := range m.Nodes {
		conn, ok := inv.EdgeNodes[node.Name]
		if !ok {
			return fmt.Errorf("edge node '%s' not found in host inventory", node.Name)
		}
		if conn.ExternalIP == "" {
			return fmt.Errorf("edge node '%s': external_ip required", node.Name)
		}
		user := conn.User
		if user == "" {
			user = "root"
		}
		m.Nodes[i].SSH = user + "@" + conn.ExternalIP
		m.Nodes[i].ExternalIP = conn.ExternalIP
	}
	return nil
}

// LoadEdgeWithHosts reads an edge manifest, merges host inventory if hosts_file
// is set, and validates the result.
func LoadEdgeWithHosts(path, ageKeyFile string) (*EdgeManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read edge manifest file: %w", err)
	}

	var manifest EdgeManifest
	if err := strictUnmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse edge manifest YAML: %w", err)
	}

	if manifest.HostsFile != "" {
		hostsPath := manifest.HostsFile
		if !filepath.IsAbs(hostsPath) {
			hostsPath = filepath.Join(filepath.Dir(path), hostsPath)
		}
		inv, err := LoadHostInventory(hostsPath, ageKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load host inventory: %w", err)
		}
		if err := manifest.MergeEdgeHosts(inv); err != nil {
			return nil, fmt.Errorf("merge edge hosts: %w", err)
		}
	}

	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid edge manifest: %w", err)
	}

	if dnsErr := manifest.loadDNS(path, ageKeyFile); dnsErr != nil {
		return nil, dnsErr
	}
	return &manifest, nil
}

// Validate checks the manifest for errors
// validateClusterNodeIDs enforces the shared identity invariant for hand-authored
// cluster node IDs (Kafka brokers/controllers, Postgres nodes, ClickHouse nodes):
// every ID is a positive integer and unique within its group. These IDs drive task
// names, Keeper/raft server_ids, and replica macros, so collisions silently corrupt
// provisioning. kind is used only for the error message.
func validateClusterNodeIDs(kind string, ids []int) error {
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return fmt.Errorf("%s node id must be a positive integer, got %d", kind, id)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate %s node id: %d", kind, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// validateUniqueNodeHosts rejects two nodes sharing a host. Applies only to
// topologies that run one process per host (ClickHouse, YugabyteDB) — NOT Kafka,
// which may legitimately co-locate a broker and a controller on one host.
func validateUniqueNodeHosts(kind string, hosts []string) error {
	seen := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		if _, dup := seen[h]; dup {
			return fmt.Errorf("duplicate %s node host: %s", kind, h)
		}
		seen[h] = struct{}{}
	}
	return nil
}

func validateDatabaseRuntimeRoles(scope string, databases []DatabaseConfig) error {
	for _, database := range databases {
		name := strings.TrimSpace(database.Name)
		owner := strings.TrimSpace(database.Owner)
		if owner == "" {
			owner = name
		}
		runtimeRole := strings.TrimSpace(database.RuntimeRole)
		if runtimeRole != "" && runtimeRole == owner {
			return fmt.Errorf("%s database %q: runtime_role %q must differ from owner", scope, name, runtimeRole)
		}
	}
	return nil
}

func (m *Manifest) Validate() error {
	if m.Version == "" {
		return fmt.Errorf("version is required")
	}

	if m.Type == "" {
		return fmt.Errorf("type is required (cluster or edge)")
	}

	if m.Type != "cluster" && m.Type != "edge" {
		return fmt.Errorf("type must be 'cluster' or 'edge', got: %s", m.Type)
	}

	if bundle := strings.TrimSpace(m.InternalCABundle); bundle != "" && filepath.IsAbs(bundle) {
		return fmt.Errorf("internal_ca_bundle: absolute path %q is not allowed — use a path relative to the manifest directory", bundle)
	}

	// Validate hosts exist
	if m.Type == "cluster" && len(m.Hosts) == 0 {
		return fmt.Errorf("cluster type requires at least one host")
	}

	// Validate each host has an external_ip for SSH/bootstrap. WireGuard
	// identity is validated explicitly by mesh/provisioning flows so local
	// dev manifests without Privateer can still parse.
	for name, host := range m.Hosts {
		if host.DNS != nil {
			if err := host.DNS.Validate(); err != nil {
				return fmt.Errorf("host %q dns: %w", name, err)
			}
		}
		if host.ExternalIP == "" {
			return fmt.Errorf("host '%s': external_ip is required", name)
		}
	}

	// Credential-bearing media services (foghorn/chandler) carry per-cluster STORAGE_S3_* env and bind to a single
	// per-cell immutable descriptor. Cluster assignment is modelled M:N generally, but for these services a
	// multi-cluster declaration would silently render one cell's credentials/descriptor to replicas of another (every
	// consumer uses Clusters[0]) and let adoption converge only one cell. Require exactly one cluster — one alias per
	// cell — rather than selecting the first element.
	for name, svc := range m.Services {
		if !svc.Enabled {
			continue
		}
		deploy := svc.Deploy
		if deploy == "" {
			deploy = name
		}
		if (deploy == "foghorn" || deploy == "chandler") && len(svc.Clusters) > 1 {
			return fmt.Errorf("service '%s' (deploy '%s') declares %d clusters %v — a credential-bearing media service must declare exactly one cluster (one alias per cell); split it into per-cell aliases", name, deploy, len(svc.Clusters), svc.Clusters)
		}
	}

	// The S3 descriptor is immutable and its prefix is part of it: a cluster that declares a bucket MUST declare an
	// explicit prefix (an absent prefix is incomplete, indistinguishable at deploy time from a real omission). Use
	// s3_prefix: "" for a genuinely empty prefix. This catches the common gitops mistake of declaring bucket without
	// prefix, which would leave Quartermaster and the deployed STORAGE_S3_PREFIX env disagreeing.
	for id, cc := range m.Clusters {
		if strings.TrimSpace(cc.S3Bucket) != "" && cc.S3Prefix == nil {
			return fmt.Errorf("cluster '%s' declares s3_bucket but no s3_prefix — declare the prefix explicitly (use s3_prefix: \"\" for a genuinely empty prefix); it is part of the immutable descriptor Quartermaster and the deployed STORAGE_S3_PREFIX env must agree on", id)
		}
	}

	// Validate host references in infrastructure
	if err := m.validateDatabaseDeployments(); err != nil {
		return err
	}
	if m.Infrastructure.Postgres != nil && m.Infrastructure.Postgres.Enabled {
		if err := validateDatabaseRuntimeRoles("postgres", m.Infrastructure.Postgres.Databases); err != nil {
			return err
		}
		for _, pgHost := range m.Infrastructure.Postgres.AllHosts() {
			if _, ok := m.Hosts[pgHost]; !ok {
				return fmt.Errorf("postgres host '%s' not found in hosts", pgHost)
			}
		}
		if len(m.Infrastructure.Postgres.Nodes) > 0 {
			pgIDs := make([]int, 0, len(m.Infrastructure.Postgres.Nodes))
			pgNodeHosts := make([]string, 0, len(m.Infrastructure.Postgres.Nodes))
			for _, n := range m.Infrastructure.Postgres.Nodes {
				pgIDs = append(pgIDs, n.ID)
				pgNodeHosts = append(pgNodeHosts, n.Host)
			}
			if err := validateClusterNodeIDs("postgres", pgIDs); err != nil {
				return err
			}
			if err := validateUniqueNodeHosts("postgres", pgNodeHosts); err != nil {
				return err
			}
		}
		seenPostgresInstances := map[string]struct{}{}
		for _, inst := range m.Infrastructure.Postgres.Instances {
			if strings.TrimSpace(inst.Name) == "" {
				return fmt.Errorf("postgres instance name is required")
			}
			if _, exists := seenPostgresInstances[inst.Name]; exists {
				return fmt.Errorf("duplicate postgres instance '%s'", inst.Name)
			}
			seenPostgresInstances[inst.Name] = struct{}{}
			if strings.TrimSpace(inst.Host) == "" {
				return fmt.Errorf("postgres instance '%s': host is required", inst.Name)
			}
			if _, ok := m.Hosts[inst.Host]; !ok {
				return fmt.Errorf("postgres instance '%s' host '%s' not found in hosts", inst.Name, inst.Host)
			}
			if err := validateDatabaseRuntimeRoles("postgres instance "+inst.Name, inst.Databases); err != nil {
				return err
			}
		}
	}

	if ch := m.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
		// `host:` was removed — ClickHouse is always a Replicated cluster (N>=1).
		// Tombstone the old field with a clear migration error.
		if ch.Host != "" {
			return fmt.Errorf("clickhouse.host was removed; use clickhouse.nodes: [{host: %q, id: 1}]", ch.Host)
		}
		if len(ch.Nodes) == 0 {
			return fmt.Errorf("clickhouse: at least one entry in 'nodes' is required when enabled")
		}
		chIDs := make([]int, 0, len(ch.Nodes))
		chHosts := make([]string, 0, len(ch.Nodes))
		for _, node := range ch.Nodes {
			if _, ok := m.Hosts[node.Host]; !ok {
				return fmt.Errorf("clickhouse.node host '%s' not found in hosts", node.Host)
			}
			chIDs = append(chIDs, node.ID)
			chHosts = append(chHosts, node.Host)
		}
		if err := validateClusterNodeIDs("clickhouse", chIDs); err != nil {
			return err
		}
		if err := validateUniqueNodeHosts("clickhouse", chHosts); err != nil {
			return err
		}
		// N>1 is refused after id/host validation. The operational model permits only a
		// single ClickHouse node because bootstrap and direct ops target one coordinator;
		// rejecting larger manifests prevents silent partial apply.
		if len(ch.Nodes) > 1 {
			return fmt.Errorf("clickhouse: multi-node (%d nodes) is unsupported; declare exactly one node", len(ch.Nodes))
		}
		// read_endpoint/write_endpoint are host-key overrides for the service
		// CLICKHOUSE_ADDR (migration cutover); when set they must resolve to a host.
		for _, ep := range []struct{ field, host string }{
			{"read_endpoint", ch.ReadEndpoint},
			{"write_endpoint", ch.WriteEndpoint},
		} {
			if ep.host != "" {
				if _, ok := m.Hosts[ep.host]; !ok {
					return fmt.Errorf("clickhouse.%s host '%s' not found in hosts", ep.field, ep.host)
				}
			}
		}
	}

	if m.Infrastructure.Kafka != nil && m.Infrastructure.Kafka.Enabled {
		for _, broker := range m.Infrastructure.Kafka.Brokers {
			if _, ok := m.Hosts[broker.Host]; !ok {
				return fmt.Errorf("kafka.broker host '%s' not found in hosts", broker.Host)
			}
		}
		if len(m.Infrastructure.Kafka.Brokers) < 1 {
			return fmt.Errorf("kafka requires at least 1 broker")
		}
		if m.Infrastructure.Kafka.ClusterID == "" {
			return fmt.Errorf("kafka.cluster_id is required (generate with: kafka-storage.sh random-uuid)")
		}
		// Shared id>0 + uniqueness invariant; Kafka may co-locate hosts so no
		// unique-host check here.
		brokerIDs := make([]int, 0, len(m.Infrastructure.Kafka.Brokers))
		seenBrokerIDs := make(map[int]bool)
		for _, broker := range m.Infrastructure.Kafka.Brokers {
			brokerIDs = append(brokerIDs, broker.ID)
			seenBrokerIDs[broker.ID] = true
		}
		if err := validateClusterNodeIDs("kafka broker", brokerIDs); err != nil {
			return err
		}

		if len(m.Infrastructure.Kafka.Controllers) > 0 {
			if len(m.Infrastructure.Kafka.Controllers) < 3 {
				return fmt.Errorf("kafka dedicated controllers require at least 3 for quorum fault tolerance")
			}
			ctrlIDs := make([]int, 0, len(m.Infrastructure.Kafka.Controllers))
			for _, ctrl := range m.Infrastructure.Kafka.Controllers {
				if _, ok := m.Hosts[ctrl.Host]; !ok {
					return fmt.Errorf("kafka.controller host '%s' not found in hosts", ctrl.Host)
				}
				// Kafka-specific: broker and controller IDs share one space.
				if seenBrokerIDs[ctrl.ID] {
					return fmt.Errorf("kafka controller id %d conflicts with broker id", ctrl.ID)
				}
				if ctrl.DirID == "" {
					return fmt.Errorf("kafka.controllers[%d].dir_id is required (generate with: kafka-storage.sh random-uuid)", ctrl.ID)
				}
				ctrlIDs = append(ctrlIDs, ctrl.ID)
			}
			if err := validateClusterNodeIDs("kafka controller", ctrlIDs); err != nil {
				return err
			}
		}

		brokerCount := len(m.Infrastructure.Kafka.Brokers)
		for _, topic := range m.Infrastructure.Kafka.Topics {
			if topic.ReplicationFactor > brokerCount {
				return fmt.Errorf("kafka topic %q: replication_factor (%d) exceeds broker count (%d)",
					topic.Name, topic.ReplicationFactor, brokerCount)
			}
		}
		topLevelAggregator := m.Infrastructure.Kafka.Role == "" || m.Infrastructure.Kafka.Role == "aggregator"
		if err := validateKafkaTopics("kafka", m.Infrastructure.Kafka.Topics, brokerCount, topLevelAggregator); err != nil {
			return err
		}
		if m.Infrastructure.Kafka.MinInSyncReplicas > 0 {
			for _, topic := range m.Infrastructure.Kafka.Topics {
				if topic.ReplicationFactor > 0 && m.Infrastructure.Kafka.MinInSyncReplicas > topic.ReplicationFactor {
					return fmt.Errorf("kafka topic %q: min_insync_replicas (%d) exceeds topic replication_factor (%d)",
						topic.Name, m.Infrastructure.Kafka.MinInSyncReplicas, topic.ReplicationFactor)
				}
			}
		}

		// Exactly one Kafka cluster owns aggregate mirrored topics.
		validKafkaRole := func(r string) bool { return r == "" || r == "aggregator" || r == "regional" }
		if !validKafkaRole(m.Infrastructure.Kafka.Role) {
			return fmt.Errorf("kafka.role must be 'aggregator' or 'regional', got %q", m.Infrastructure.Kafka.Role)
		}
		aggregatorCount := 0
		topLevelRole := m.Infrastructure.Kafka.Role
		if topLevelRole == "" {
			topLevelRole = "aggregator"
		}
		if topLevelRole == "aggregator" {
			aggregatorCount++
		}
		seenRegionIDs := map[string]bool{}
		if m.Infrastructure.Kafka.RegionID != "" {
			seenRegionIDs[m.Infrastructure.Kafka.RegionID] = true
		}
		for i, rc := range m.Infrastructure.Kafka.Regional {
			if rc.RegionID == "" {
				return fmt.Errorf("kafka.regional[%d]: region_id is required", i)
			}
			if seenRegionIDs[rc.RegionID] {
				return fmt.Errorf("kafka.regional[%d]: duplicate region_id %q", i, rc.RegionID)
			}
			seenRegionIDs[rc.RegionID] = true
			if !validKafkaRole(rc.Role) {
				return fmt.Errorf("kafka.regional[%d] (%s): role must be 'aggregator' or 'regional', got %q", i, rc.RegionID, rc.Role)
			}
			if err := validateKafkaTopics(fmt.Sprintf("kafka.regional[%d] (%s)", i, rc.RegionID), rc.Topics, len(rc.Brokers), rc.Role == "aggregator"); err != nil {
				return err
			}
			if rc.Role == "aggregator" {
				aggregatorCount++
			}
		}
		if aggregatorCount > 1 {
			return fmt.Errorf("kafka: at most one cluster may have role 'aggregator' (found %d)", aggregatorCount)
		}
		if aggregatorCount == 0 {
			return fmt.Errorf("kafka: exactly one cluster must have role 'aggregator' (top-level defaults to aggregator when role is unset)")
		}
	}

	// Validate clusters
	defaultClusterCount := 0
	for id, cluster := range m.Clusters {
		if id == "" {
			return fmt.Errorf("cluster ID must be non-empty")
		}
		if cluster.Name == "" {
			return fmt.Errorf("cluster '%s': name is required", id)
		}
		if cluster.Type == "" {
			return fmt.Errorf("cluster '%s': type is required", id)
		}
		if cluster.Default {
			defaultClusterCount++
		}
		if cluster.OwnerTenant != "" && cluster.OwnerTenant != "frameworks" {
			if !validBootstrapTenantAlias(cluster.OwnerTenant) {
				return fmt.Errorf("cluster '%s': owner_tenant must be 'frameworks' or a bootstrap tenant alias matching ^[a-z][a-z0-9-]*$, got %q", id, cluster.OwnerTenant)
			}
		}
		if cluster.Pricing != nil {
			validModels := map[string]bool{"free_unmetered": true, "metered": true, "monthly": true, "tier_inherit": true, "custom": true}
			if cluster.Pricing.Model == "" {
				return fmt.Errorf("cluster '%s': pricing.model is required when pricing block is present", id)
			}
			if !validModels[cluster.Pricing.Model] {
				return fmt.Errorf("cluster '%s': pricing.model must be one of free_unmetered, metered, monthly, tier_inherit, custom; got %q", id, cluster.Pricing.Model)
			}
		}
	}
	if defaultClusterCount > 1 {
		return fmt.Errorf("at most one cluster may have default: true (found %d)", defaultClusterCount)
	}

	// Validate host cluster references
	for hostName, host := range m.Hosts {
		if host.Cluster != "" && len(m.Clusters) > 0 {
			if _, ok := m.Clusters[host.Cluster]; !ok {
				return fmt.Errorf("host '%s' references undefined cluster '%s'", hostName, host.Cluster)
			}
		}
	}

	// Services that auto-scope to manifest hosts when no explicit placement is given
	autoScopedServices := map[string]bool{"privateer": true}

	// Validate service host references
	for name, svc := range m.Services {
		deployName, ok := servicedefs.DeployName(name, svc.Deploy)
		if !ok {
			return fmt.Errorf("unknown service '%s' (not in service registry)", name)
		}
		if _, ok := m.Interfaces[name]; ok {
			return fmt.Errorf("service '%s' also defined in interfaces (duplicate name)", name)
		}
		if _, ok := m.Observability[name]; ok {
			return fmt.Errorf("service '%s' also defined in observability (duplicate name)", name)
		}
		if svc.Enabled && svc.Host == "" && len(svc.Hosts) == 0 && !autoScopedServices[deployName] {
			return fmt.Errorf("service '%s' is enabled but has no host or hosts defined", name)
		}
		if svc.Cluster != "" && len(svc.Clusters) > 0 {
			return fmt.Errorf("service '%s' sets both 'cluster' and 'clusters'; use one (clusters: [...] is the M:N form, cluster: <id> is shorthand)", name)
		}
		if svc.Cluster != "" && len(m.Clusters) > 0 {
			if _, ok := m.Clusters[svc.Cluster]; !ok {
				return fmt.Errorf("service '%s' references undefined cluster '%s'", name, svc.Cluster)
			}
		}
		for _, c := range svc.Clusters {
			if len(m.Clusters) == 0 {
				break
			}
			if _, ok := m.Clusters[c]; !ok {
				return fmt.Errorf("service '%s' references undefined cluster '%s' (in clusters)", name, c)
			}
		}
		// For cluster-scoped Bunny services, any explicit cluster pin must be a
		// media/edge cluster. Physical placement (host/hosts) is independent
		// and can live on a core/control cluster — this only checks logical
		// assignment.
		if isClusterScopedBunnyDeploy(name, svc.Deploy) && len(m.Clusters) > 0 {
			pins := append([]string{}, svc.Clusters...)
			if svc.Cluster != "" {
				pins = append(pins, svc.Cluster)
			}
			for _, c := range pins {
				cfg, ok := m.Clusters[c]
				if !ok {
					continue
				}
				if cfg.Type != "edge" && !slices.Contains(cfg.Roles, "media") {
					return fmt.Errorf("service '%s' is media/cluster-scoped and cannot be pinned to cluster '%s' (cluster must be type=edge or have role=media)", name, c)
				}
			}
		}
		if svc.Host != "" {
			if _, ok := m.Hosts[svc.Host]; !ok {
				return fmt.Errorf("service '%s' host '%s' not found in hosts", name, svc.Host)
			}
		}
		for _, h := range svc.Hosts {
			if _, ok := m.Hosts[h]; !ok {
				return fmt.Errorf("service '%s' host '%s' not found in hosts", name, h)
			}
		}
	}

	for name, iface := range m.Interfaces {
		if _, ok := servicedefs.Lookup(name); !ok {
			return fmt.Errorf("unknown interface '%s' (not in service registry)", name)
		}
		if _, ok := m.Observability[name]; ok {
			return fmt.Errorf("interface '%s' also defined in observability (duplicate name)", name)
		}
		if iface.Enabled && iface.Host == "" && len(iface.Hosts) == 0 {
			return fmt.Errorf("interface '%s' is enabled but has no host or hosts defined", name)
		}
		if iface.Host != "" {
			if _, ok := m.Hosts[iface.Host]; !ok {
				return fmt.Errorf("interface '%s' host '%s' not found in hosts", name, iface.Host)
			}
		}
		for _, h := range iface.Hosts {
			if _, ok := m.Hosts[h]; !ok {
				return fmt.Errorf("interface '%s' host '%s' not found in hosts", name, h)
			}
		}
	}

	// Validate observability services if provided
	for name, obs := range m.Observability {
		if _, ok := servicedefs.Lookup(name); !ok {
			return fmt.Errorf("unknown observability service '%s' (not in service registry)", name)
		}
		if obs.Enabled && obs.Host == "" && len(obs.Hosts) == 0 {
			return fmt.Errorf("observability '%s' is enabled but has no host or hosts defined", name)
		}
		if obs.Host != "" {
			if _, ok := m.Hosts[obs.Host]; !ok {
				return fmt.Errorf("observability '%s' host '%s' not found in hosts", name, obs.Host)
			}
		}
		for _, h := range obs.Hosts {
			if _, ok := m.Hosts[h]; !ok {
				return fmt.Errorf("observability '%s' host '%s' not found in hosts", name, h)
			}
		}
		// Provisioning disables Alertmanager HA gossip, so a second instance
		// would deduplicate nothing and send every notification twice.
		if name == "alertmanager" && obs.Enabled && len(resolveServiceHosts(obs)) > 1 {
			return fmt.Errorf("observability 'alertmanager' declares %d hosts; Alertmanager runs on a single host", len(resolveServiceHosts(obs)))
		}
	}

	if err := m.validatePortCollisions(); err != nil {
		return err
	}

	return nil
}

var bootstrapTenantAliasRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

func validBootstrapTenantAlias(alias string) bool {
	return bootstrapTenantAliasRE.MatchString(alias)
}

// GetHost returns a host by name
func (m *Manifest) GetHost(name string) (Host, bool) {
	host, ok := m.Hosts[name]
	return host, ok
}

// WireguardListenPort returns the UDP port hostName's WireGuard interface
// listens on: the host's wireguard_port, else the cluster's wireguard
// listen_port, else servicedefs.WireGuardPort. ok is false for a host that is
// not a mesh member (no wireguard_ip), which runs no WireGuard listener.
func (m *Manifest) WireguardListenPort(hostName string) (port int, ok bool) {
	h, found := m.Hosts[hostName]
	if !found || h.WireguardIP == "" {
		return 0, false
	}
	switch {
	case h.WireguardPort > 0:
		return h.WireguardPort, true
	case m.WireGuard != nil && m.WireGuard.ListenPort > 0:
		return m.WireGuard.ListenPort, true
	}
	return servicedefs.WireGuardPort, true
}

// MeshAddress returns the WireGuard mesh address for hostName, or hostName if
// the host is unknown/unconfigured. Callers that need the SSH/bootstrap
// address should use GetHost(...).ExternalIP instead.
func (m *Manifest) MeshAddress(hostName string) string {
	h, ok := m.Hosts[hostName]
	if !ok {
		return hostName
	}
	if h.WireguardIP != "" {
		return h.WireguardIP
	}
	return hostName
}

// GetInfrastructureHosts returns all hosts that have infrastructure role
func (m *Manifest) GetInfrastructureHosts() []string {
	var hosts []string
	for name, host := range m.Hosts {
		if slices.Contains(host.Roles, "infrastructure") {
			hosts = append(hosts, name)
		}
	}
	return hosts
}

// GetAllHosts returns all host names
func (m *Manifest) GetAllHosts() []string {
	hosts := make([]string, 0, len(m.Hosts))
	for name := range m.Hosts {
		hosts = append(hosts, name)
	}
	return hosts
}

// ResolveCluster returns the cluster ID for a service.
// Priority: explicit service.cluster > role-based match > single cluster > fallback.
func (m *Manifest) ResolveCluster(serviceName string) string {
	// Check explicit assignment on the service
	if svc, ok := m.Services[serviceName]; ok && svc.Cluster != "" {
		return svc.Cluster
	}
	if iface, ok := m.Interfaces[serviceName]; ok && iface.Cluster != "" {
		return iface.Cluster
	}

	if len(m.Clusters) == 0 {
		return fmt.Sprintf("%s-%s", m.Type, m.Profile)
	}

	// Role-based: match the service's role against cluster roles
	if svcDef, ok := servicedefs.Lookup(serviceName); ok && svcDef.Role != "" {
		for clusterID, cluster := range m.Clusters {
			if slices.Contains(cluster.Roles, svcDef.Role) {
				return clusterID
			}
		}
	}

	// Single cluster defined — use it
	if len(m.Clusters) == 1 {
		for id := range m.Clusters {
			return id
		}
	}

	return fmt.Sprintf("%s-%s", m.Type, m.Profile)
}

// HostCluster returns the cluster ID for a host.
// Priority: explicit host.cluster > single-cluster shortcut > empty.
func (m *Manifest) HostCluster(hostName string) string {
	host, ok := m.Hosts[hostName]
	if !ok {
		return ""
	}
	if host.Cluster != "" {
		return host.Cluster
	}
	// Single cluster — all hosts implicitly belong to it
	if len(m.Clusters) == 1 {
		for id := range m.Clusters {
			return id
		}
	}
	return ""
}

// AllClusterIDs returns all cluster IDs from the manifest.
// If no clusters section exists, returns the single auto-generated ID.
func (m *Manifest) AllClusterIDs() []string {
	if len(m.Clusters) == 0 {
		return []string{fmt.Sprintf("%s-%s", m.Type, m.Profile)}
	}
	ids := make([]string, 0, len(m.Clusters))
	for id := range m.Clusters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Save writes a cluster manifest back to disk.
func Save(path string, manifest *Manifest) error {
	data, err := yaml.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	return os.WriteFile(path, data, 0644)
}

// PatchManifestField sets a single top-level scalar key in the manifest's SOURCE YAML in place, preserving every
// other key, its order, and all comments. It edits the raw source document via a yaml.Node round-trip rather than
// re-serializing a parsed/resolved Manifest: the resolved manifest carries SOPS-decrypted host inventory merged from
// hosts_file, so marshaling IT would both inline those secrets into the plaintext manifest and clobber the operator's
// comments. Use this for narrow operator-set fields like the release channel.
func PatchManifestField(path, key, value string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read manifest file: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("failed to parse manifest YAML: %w", err)
	}
	root := &doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return fmt.Errorf("manifest %s is empty", path)
		}
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("manifest %s is not a YAML mapping", path)
	}
	setMappingScalar(root, key, value)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2) // match the manifests' 2-space style so the patch is minimal
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("failed to finalize manifest: %w", err)
	}
	return os.WriteFile(path, buf.Bytes(), 0644)
}

// setMappingScalar sets key=value in a YAML mapping node, updating the existing value in place (keeping its comments)
// or appending a new key/value pair when the key is absent.
func setMappingScalar(m *yaml.Node, key, value string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1].Kind = yaml.ScalarNode
			m.Content[i+1].Tag = "!!str"
			m.Content[i+1].Value = value
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

// LoadEdgeManifest reads and parses an edge manifest file (edges.yaml)
func LoadEdgeManifest(path string) (*EdgeManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read edge manifest file: %w", err)
	}

	var manifest EdgeManifest
	if err := strictUnmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse edge manifest YAML: %w", err)
	}

	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid edge manifest: %w", err)
	}

	if dnsErr := manifest.loadDNS(path, ""); dnsErr != nil {
		return nil, dnsErr
	}
	return &manifest, nil
}

// Validate checks the edge manifest for errors
func (m *EdgeManifest) Validate() error {
	if m.Version == "" {
		return fmt.Errorf("version is required")
	}

	if m.RootDomain == "" && m.PoolDomain == "" {
		return fmt.Errorf("at least one of root_domain or pool_domain is required")
	}

	if len(m.Nodes) == 0 {
		return fmt.Errorf("at least one node is required")
	}
	if m.BandwidthMbps != nil && *m.BandwidthMbps < 0 {
		return fmt.Errorf("bandwidth_mbps must be non-negative")
	}
	if m.MaxTranscodes < 0 {
		return fmt.Errorf("max_transcodes must be non-negative")
	}
	if err := validateEdgeCapabilities(m.Capabilities); err != nil {
		return err
	}

	for i, node := range m.Nodes {
		if node.DNS != nil {
			if err := node.DNS.Validate(); err != nil {
				return fmt.Errorf("edge %q dns: %w", node.Name, err)
			}
		}
		if node.Name == "" {
			return fmt.Errorf("node[%d]: name is required", i)
		}
		if node.SSH == "" {
			return fmt.Errorf("node '%s': ssh target is required", node.Name)
		}
		if node.BandwidthMbps != nil && *node.BandwidthMbps < 0 {
			return fmt.Errorf("node '%s': bandwidth_mbps must be non-negative", node.Name)
		}
		if node.MaxTranscodes < 0 {
			return fmt.Errorf("node '%s': max_transcodes must be non-negative", node.Name)
		}
		if err := validateEdgeCapabilities(node.Capabilities); err != nil {
			return fmt.Errorf("node '%s': %w", node.Name, err)
		}
		if strings.TrimSpace(node.FoghornAddr) != "" {
			if _, err := ParseFoghornAddrs(node.FoghornAddr); err != nil {
				return fmt.Errorf("node '%s': foghorn_addr: %w", node.Name, err)
			}
		}
		if _, err := EdgeHostPins(node.HostPins, "", ""); err != nil {
			return fmt.Errorf("node '%s': host_pins: %w", node.Name, err)
		}
	}

	return nil
}

// HostPin is one hostname the edge resolves to a fixed address through
// /etc/hosts instead of DNS.
type HostPin struct {
	Hostname string
	Address  string
}

var hostPinLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// EdgeHostPins validates a node's host_pins together with the telemetry pin
// (telemetry_address for the telemetry write hostname) and returns them sorted
// by hostname. Hostnames are compared case-insensitively without a trailing
// dot; one hostname may appear only with one address.
func EdgeHostPins(pins map[string]string, telemetryHostname, telemetryAddress string) ([]HostPin, error) {
	byHost := make(map[string]string, len(pins)+1)
	add := func(rawHost, rawAddr string) error {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rawHost)), ".")
		if host == "" || len(host) > 253 {
			return fmt.Errorf("%q is not a hostname", rawHost)
		}
		for label := range strings.SplitSeq(host, ".") {
			if !hostPinLabel.MatchString(label) {
				return fmt.Errorf("%q is not a hostname", rawHost)
			}
		}
		ip := net.ParseIP(strings.TrimSpace(rawAddr))
		if ip == nil {
			return fmt.Errorf("%s: %q is not an IP address", host, rawAddr)
		}
		addr := ip.String()
		if prev, ok := byHost[host]; ok && prev != addr {
			return fmt.Errorf("%s is pinned to both %s and %s", host, prev, addr)
		}
		byHost[host] = addr
		return nil
	}
	for host, addr := range pins {
		if err := add(host, addr); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(telemetryAddress) != "" {
		if err := add(telemetryHostname, telemetryAddress); err != nil {
			return nil, fmt.Errorf("telemetry_address: %w", err)
		}
	}
	out := make([]HostPin, 0, len(byHost))
	for host, addr := range byHost {
		out = append(out, HostPin{Hostname: host, Address: addr})
	}
	slices.SortFunc(out, func(a, b HostPin) int { return strings.Compare(a.Hostname, b.Hostname) })
	return out, nil
}

// ParseFoghornAddrs splits a Foghorn control address, one host:port or a
// comma-separated list of them, into its entries. Helmsman reads the same
// format from FOGHORN_CONTROL_ADDR and fails over between the entries.
func ParseFoghornAddrs(raw string) ([]string, error) {
	var addrs []string
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, port, err := net.SplitHostPort(entry)
		if err != nil || strings.TrimSpace(host) == "" || port == "" {
			return nil, fmt.Errorf("%q is not host:port", entry)
		}
		if !slices.Contains(addrs, entry) {
			addrs = append(addrs, entry)
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no Foghorn address")
	}
	return addrs, nil
}

func validateEdgeCapabilities(caps []string) error {
	for _, cap := range caps {
		switch strings.TrimSpace(strings.ToLower(cap)) {
		case "ingest", "edge", "storage", "processing":
		default:
			return fmt.Errorf("unsupported edge capability %q", cap)
		}
	}
	return nil
}
