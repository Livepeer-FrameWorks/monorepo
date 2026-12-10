package provisioner

import (
	"context"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func clickhouseClusterTestConfig(metadata map[string]any) ServiceConfig {
	md := map[string]any{
		"clickhouse_password": "pw",
		"keeper_nodes":        []map[string]any{{"id": 1, "host": "10.88.0.7", "port": 9181}},
		"cluster_nodes":       []map[string]any{{"host": "10.88.0.7", "port": 9000}},
	}
	for k, v := range metadata {
		md[k] = v
	}
	return ServiceConfig{Version: "26.3.10.62", Metadata: md}
}

// A replicated ClickHouse without the cluster secret would run its Keeper
// tree world-open and its interserver endpoint unauthenticated.
func TestClickHouseRoleRefusesReplicatedClusterWithoutClusterSecret(t *testing.T) {
	_, err := clickhouseRoleVars(context.Background(), inventory.Host{}, clickhouseClusterTestConfig(nil), RoleBuildHelpers{})
	if err == nil || !strings.Contains(err.Error(), "CLICKHOUSE_CLUSTER_SECRET") {
		t.Fatalf("err = %v, want a refusal naming CLICKHOUSE_CLUSTER_SECRET", err)
	}
}

func TestClickHouseRoleDerivesClusterCredentialsAndDefaultsToEnforced(t *testing.T) {
	secret := strings.Repeat("ab", 32)
	vars, err := clickhouseRoleVars(context.Background(), inventory.Host{}, clickhouseClusterTestConfig(map[string]any{"cluster_secret": secret}), RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	interserver, _ := vars["clickhouse_interserver_password"].(string) //nolint:errcheck // checked below
	keeper, _ := vars["clickhouse_keeper_password"].(string)           //nolint:errcheck // checked below
	if len(interserver) != 64 || len(keeper) != 64 || interserver == keeper {
		t.Fatalf("interserver=%q keeper=%q, want two distinct derived credentials", interserver, keeper)
	}
	if strings.Contains(interserver, secret) || strings.Contains(keeper, secret) {
		t.Fatal("a role var carries the cluster secret itself")
	}
	if vars["clickhouse_cluster_auth_stage"] != ClickHouseAuthEnforced {
		t.Fatalf("stage = %v, want enforced for a cluster the CLI did not survey as staged", vars["clickhouse_cluster_auth_stage"])
	}

	staged, err := clickhouseRoleVars(context.Background(), inventory.Host{}, clickhouseClusterTestConfig(map[string]any{"cluster_secret": secret, "cluster_auth_stage": ClickHouseAuthStaged}), RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	if staged["clickhouse_cluster_auth_stage"] != ClickHouseAuthStaged {
		t.Fatalf("stage = %v, want staged", staged["clickhouse_cluster_auth_stage"])
	}
	if _, err := clickhouseRoleVars(context.Background(), inventory.Host{}, clickhouseClusterTestConfig(map[string]any{"cluster_secret": secret, "cluster_auth_stage": "open"}), RoleBuildHelpers{}); err == nil {
		t.Fatal("unknown stage accepted")
	}
}

// The frameworks and analytics users admitted every network; they now admit
// loopback, the host's Docker bridges and the mesh only.
func TestClickHouseRoleRestrictsClientNetworksToLoopbackDockerAndMesh(t *testing.T) {
	for _, c := range []struct {
		name     string
		host     inventory.Host
		meshCIDR string
		want     []string
	}{
		{"mesh CIDR", inventory.Host{WireguardIP: "10.88.0.7"}, "10.88.0.0/16", []string{"::1", "127.0.0.1", "172.16.0.0/12", "10.88.0.0/16"}},
		{"WireGuard address without a declared CIDR", inventory.Host{WireguardIP: "10.88.0.7"}, "", []string{"::1", "127.0.0.1", "172.16.0.0/12", "10.88.0.7/32"}},
		{"single host", inventory.Host{}, "", []string{"::1", "127.0.0.1", "172.16.0.0/12"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			metadata := map[string]any{"cluster_secret": strings.Repeat("ab", 32)}
			if c.meshCIDR != "" {
				metadata["mesh_cidr"] = c.meshCIDR
			}
			vars, err := clickhouseRoleVars(context.Background(), c.host, clickhouseClusterTestConfig(metadata), RoleBuildHelpers{})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := vars["clickhouse_client_networks"].([]string) //nolint:errcheck // compared below
			if !slices.Equal(got, c.want) {
				t.Fatalf("networks = %v, want %v", got, c.want)
			}
			for _, network := range got {
				if network == "::/0" || network == "0.0.0.0/0" {
					t.Fatalf("networks admit everything: %v", got)
				}
			}
		})
	}
}

func TestClickHouseRoleClosesKeeperControlSurface(t *testing.T) {
	keeper := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/clickhouse/templates/keeper_config.xml.j2")
	if !strings.Contains(keeper, "<enable_reconfiguration>false</enable_reconfiguration>") {
		t.Fatal("Keeper accepts reconfig requests from any client")
	}
	if !strings.Contains(keeper, "<four_letter_word_white_list>{{ clickhouse_keeper_four_letter_words }}</four_letter_word_white_list>") {
		t.Fatal("Keeper uses the stock four-letter-word list")
	}
	defaults := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/clickhouse/defaults/main.yml")
	for _, word := range []string{"rcvr", "csnp", "rqld", "ydld", "crst", "srst"} {
		for line := range strings.SplitSeq(defaults, "\n") {
			if strings.HasPrefix(line, "clickhouse_keeper_four_letter_words:") && strings.Contains(line, word) {
				t.Fatalf("Keeper admits the control word %q: %s", word, line)
			}
		}
	}
	if strings.Contains(defaults, "{'password': 'readonly'}") {
		t.Fatal("the readonly user falls back to the well-known password")
	}
}
