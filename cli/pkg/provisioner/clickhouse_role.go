package provisioner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// clickhouseRoleVars translates the manifest's clickhouse.* config into the
// role's variable surface, which in turn feeds idealista.clickhouse.
func clickhouseRoleVars(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error) {
	version, err := infrastructureVersion("clickhouse", config)
	if err != nil {
		return nil, fmt.Errorf("resolve clickhouse version: %w", err)
	}
	port := config.Port
	if port == 0 {
		port = 9000
	}
	pwd := metaString(config.Metadata, "password")
	if pwd == "" {
		pwd = metaString(config.Metadata, "clickhouse_password")
	}

	vars := map[string]any{
		"clickhouse_version":          version,
		"clickhouse_port_tcp":         port,
		"clickhouse_default_password": pwd,
	}
	if readonlyPwd := metaString(config.Metadata, "clickhouse_readonly_password"); readonlyPwd != "" {
		vars["clickhouse_readonly_password"] = readonlyPwd
	}
	if listenHosts := metaStringSlice(config.Metadata, "listen_hosts"); len(listenHosts) > 0 {
		vars["clickhouse_listen_hosts"] = listenHosts
	} else if listen, ok := config.Metadata["listen_host"].(string); ok && listen != "" {
		vars["clickhouse_listen_host"] = listen
	} else {
		// Loopback for local clients and scrapes, the WireGuard address for
		// services at <host>.internal, replicas and Keeper peers. A host
		// without one is a single-host cluster and listens on loopback only.
		vars["clickhouse_listen_hosts"] = loopbackAndMeshAddrs(host)
	}
	// The role's frameworks user admits every network and is password-protected
	// only when a password is set.
	listen, _ := vars["clickhouse_listen_hosts"].([]string) //nolint:errcheck // absent when a single listen_host is set
	if single, ok := vars["clickhouse_listen_host"].(string); ok {
		listen = append(listen, single)
	}
	if strings.TrimSpace(pwd) == "" && listensBeyondLoopback(listen) {
		return nil, fmt.Errorf("clickhouse: listens on %v beyond loopback without a password; set clickhouse_password", listen)
	}
	if httpPort, ok := config.Metadata["http_port"].(int); ok && httpPort > 0 {
		vars["clickhouse_port_http"] = httpPort
	}
	if dbs, ok := config.Metadata["databases"].([]string); ok && len(dbs) > 0 {
		vars["clickhouse_databases"] = dbs
	}
	if items, ok := config.Metadata["clickhouse_seed_items"].([]map[string]any); ok && len(items) > 0 {
		vars["clickhouse_seed_items"] = items
	}
	if items, ok := config.Metadata["named_collections"].([]map[string]any); ok && len(items) > 0 {
		vars["clickhouse_named_collections"] = items
	}
	if pw := metaString(config.Metadata, "clickhouse_analytics_password"); pw != "" {
		vars["clickhouse_analytics_password"] = pw
	}
	if items, ok := config.Metadata["clickhouse_schema_items"].([]map[string]any); ok && len(items) > 0 {
		vars["clickhouse_schema_items"] = items
	}
	if items, ok := config.Metadata["clickhouse_migrate_items"].([]map[string]any); ok && len(items) > 0 {
		vars["clickhouse_migrate_items"] = items
	}
	// Replicated-cluster topology. The CLI supplies these for every enabled
	// ClickHouse node; direct role use can omit them to run without Keeper.
	if clusterName := metaString(config.Metadata, "cluster_name"); clusterName != "" {
		vars["clickhouse_cluster_name"] = clusterName
	}
	if shard := metaString(config.Metadata, "shard"); shard != "" {
		vars["clickhouse_shard"] = shard
	}
	if replica := metaString(config.Metadata, "replica"); replica != "" {
		vars["clickhouse_replica"] = replica
	}
	if nodes, ok := config.Metadata["cluster_nodes"].([]map[string]any); ok && len(nodes) > 0 {
		vars["clickhouse_cluster_nodes"] = nodes
	}
	vars["clickhouse_client_networks"] = clickhouseClientNetworks(host, metaString(config.Metadata, "mesh_cidr"))
	if keeper, ok := config.Metadata["keeper_nodes"].([]map[string]any); ok && len(keeper) > 0 {
		if err := clickhouseClusterAuthVars(vars, config.Metadata); err != nil {
			return nil, err
		}
		vars["clickhouse_keeper_nodes"] = keeper
		// Keeper ports sourced from the single servicedefs catalog so the
		// templates never hardcode them and accounting (ports.go) stays in sync.
		vars["clickhouse_keeper_client_port"] = servicedefs.ClickHouseKeeperClientPort
		vars["clickhouse_keeper_raft_port"] = servicedefs.ClickHouseKeeperRaftPort
	}
	if id, ok := config.Metadata["node_id"].(int); ok && id > 0 {
		vars["clickhouse_keeper_id"] = id
	}
	return vars, nil
}

// ClickHouse cluster auth stages. A replicated cluster's servers switch to the
// Keeper identity and interserver credentials together, by a coordinated
// reload (ActivateClickHouseClusterAuth): a server holding the identity creates
// Keeper nodes only identity holders can read, and a replica presenting
// interserver credentials is refused by one that has none configured.
const (
	// ClickHouseAuthStaged renders the credentials next to the server config
	// without activating them; a server keeps its current Keeper session and
	// interserver settings.
	ClickHouseAuthStaged = "staged"
	// ClickHouseAuthEnforced activates the credentials, refuses interserver
	// requests without them and restricts every pre-existing open Keeper node
	// to the identity.
	ClickHouseAuthEnforced = "enforced"
)

// clickhouseClusterAuthVars derives a replicated cluster's interserver
// password and Keeper identity password from the cluster secret.
func clickhouseClusterAuthVars(vars, metadata map[string]any) error {
	secret := metaString(metadata, "cluster_secret")
	if err := credentials.ValidateClickHouseClusterSecret(secret); err != nil {
		return fmt.Errorf("clickhouse: %w", err)
	}
	interserver, err := credentials.DeriveClickHouseClusterCredential(secret, credentials.ClickHouseInterserverCredential)
	if err != nil {
		return err
	}
	keeper, err := credentials.DeriveClickHouseClusterCredential(secret, credentials.ClickHouseKeeperCredential)
	if err != nil {
		return err
	}
	stage := metaString(metadata, "cluster_auth_stage")
	switch stage {
	case "":
		stage = ClickHouseAuthEnforced
	case ClickHouseAuthStaged, ClickHouseAuthEnforced:
	default:
		return fmt.Errorf("clickhouse: unknown cluster auth stage %q", stage)
	}
	vars["clickhouse_interserver_password"] = interserver
	vars["clickhouse_keeper_password"] = keeper
	vars["clickhouse_cluster_auth_stage"] = stage
	return nil
}

// clickhouseClientNetworks lists the networks the frameworks and analytics
// users log in from: loopback, the mesh (services and Metabase on peers dial
// <host>.internal) and this host's Docker bridges (a container reaches the
// host's ClickHouse on the WireGuard address from its bridge address). A host
// without a mesh is a single-host cluster.
func clickhouseClientNetworks(host inventory.Host, meshCIDR string) []string {
	networks := []string{"::1", "127.0.0.1", "172.16.0.0/12"}
	if cidr := strings.TrimSpace(meshCIDR); cidr != "" {
		networks = append(networks, cidr)
	} else if ip := strings.TrimSpace(host.WireguardIP); ip != "" {
		networks = append(networks, ip+"/32")
	}
	return networks
}

func clickhouseRoleDetect(ctx context.Context, host inventory.Host, _ ServiceConfig, helpers RoleBuildHelpers) (*detect.ServiceState, error) {
	if host.ExternalIP == "127.0.0.1" || host.ExternalIP == "localhost" {
		return &detect.ServiceState{Exists: false, Running: false}, nil
	}
	runner, err := helpers.SSHPool.Get(&ssh.ConnectionConfig{
		Address: host.ExternalIP, Port: 22, User: host.User, HostName: host.Name, Timeout: 10 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return detectByProbes(ctx, runner,
		"systemctl is-active clickhouse-server 2>/dev/null | grep -qx active && echo RUNNING || echo NOT_RUNNING",
		"command -v clickhouse-client >/dev/null && echo EXISTS")
}
