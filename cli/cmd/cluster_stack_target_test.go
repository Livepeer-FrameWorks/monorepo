package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func stackTargetTestManifest() (*inventory.Manifest, *inventory.EdgeManifest) {
	m := &inventory.Manifest{
		Type:       "cluster",
		RootDomain: "staging.example.net",
		Hosts: map[string]inventory.Host{
			"core": {ExternalIP: "10.0.0.16", User: "ops"},
			"eu-1": {ExternalIP: "10.0.0.17", User: "ops", Cluster: "regional-eu"},
			"eu-2": {ExternalIP: "10.0.0.18", User: "ops", Cluster: "regional-eu"},
			"us-1": {ExternalIP: "10.0.0.20", User: "ops", Cluster: "regional-us"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"core-central": {Type: "central", Roles: []string{"control"}},
			"media-us":     {Type: "edge", Roles: []string{"media"}},
			"media-eu":     {Type: "edge", Roles: []string{"media"}, Default: true, S3Endpoint: "https://objects.example.net", S3Region: "hel1"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Enabled: true, Engine: "yugabyte",
				Instances: []inventory.PostgresInstance{{Name: "local", Host: "core"}}},
		},
		Services: map[string]inventory.ServiceConfig{
			"bridge":          {Enabled: true, Hosts: []string{"eu-1", "eu-2", "us-1"}},
			"commodore":       {Enabled: true, Host: "core"},
			"purser":          {Enabled: true, Host: "core"},
			"periscope-query": {Enabled: true, Host: "core"},
			"foghorn-eu":      {Enabled: true, Deploy: "foghorn", Hosts: []string{"eu-1"}, Cluster: "media-eu"},
			"foghorn-us":      {Enabled: true, Deploy: "foghorn", Hosts: []string{"us-1"}, Cluster: "media-us"},
			"lp-gateway-eu":   {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"eu-1", "eu-2"}, Cluster: "media-eu"},
			"skipper":         {Enabled: false, Host: "core"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"chartroom": {Enabled: true, Host: "core"},
			"foredeck":  {Enabled: true, Host: "core"},
			"logbook":   {Enabled: true, Host: "core"},
		},
	}
	edges := &inventory.EdgeManifest{
		RootDomain: "staging.example.net",
		ClusterID:  "media-eu",
		Nodes: []inventory.EdgeNode{
			{Name: "edge-us-node", Subdomain: "edge-us", Cluster: "media-us", SSH: "ops@10.0.0.24"},
			{Name: "edge-eu-node", Subdomain: "edge-eu", SSH: "ops@10.0.0.23"},
		},
	}
	return m, edges
}

func stackTargetEnvMap(t *testing.T, target *stackTarget) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, kv := range target.env {
		if _, dup := out[kv[0]]; dup {
			t.Fatalf("%s emitted twice", kv[0])
		}
		out[kv[0]] = kv[1]
	}
	return out
}

func TestStackTargetDerivesEndpointsFromManifest(t *testing.T) {
	m, edges := stackTargetTestManifest()
	target, err := buildStackTarget(m, edges)
	if err != nil {
		t.Fatalf("buildStackTarget: %v", err)
	}
	env := stackTargetEnvMap(t, target)
	want := map[string]string{
		"BRIDGE_URL":                   "https://bridge.staging.example.net",
		"BRIDGE_WS_URL":                "wss://bridge.staging.example.net/graphql/ws",
		"STACK_ROOT_DOMAIN":            "staging.example.net",
		"CHARTROOM_URL":                "https://chartroom.staging.example.net",
		"FOREDECK_URL":                 "https://staging.example.net",
		"LOGBOOK_URL":                  "https://logbook.staging.example.net",
		"CELL_A_CLUSTER":               "media-eu", // the default media cluster is cell A
		"CELL_B_CLUSTER":               "media-us",
		"FOGHORN_A_URLS":               "https://foghorn.media-eu.staging.example.net",
		"FOGHORN_B_URL":                "https://foghorn.media-us.staging.example.net",
		"EDGE_A_RTMP":                  "rtmp://edge-eu.media-eu.staging.example.net:1935/live",
		"EDGE_B_HOST":                  "edge-us.media-us.staging.example.net",
		"STACK_EDGE_A_LOCATION_PREFIX": "https://edge-eu.media-eu.staging.example.net/",
		"STACK_EDGE_A_SERVICE":         "edge",
		"STACK_EDGE_B_SERVICE":         "edge-b",
		"FOGHORN_A_DB":                 "foghorn_a",
		"FOGHORN_B_DB":                 "foghorn_b",
		"STACK_EDGE_STORAGE_DIR":       edgeNativeStorageDir,
		"CHANDLER_URL":                 "https://chandler.media-eu.staging.example.net",
		"STACK_FOGHORN_A_SERVICES":     "foghorn-eu",
		"STACK_FOGHORN_B_SERVICES":     "foghorn-us",
		"STACK_LIVEPEER_GATEWAY_A":     "lp-gateway-eu",
		// Two Bridge replicas the scenarios can address one by one: the
		// first host and the first in another cluster.
		"BRIDGE_REPLICA_ADDRS": "10.0.0.17 10.0.0.20",
		// Cell A's artifact store, for the scenarios' read-only object listings.
		"STACK_S3_ENDPOINT": "https://objects.example.net",
		"STACK_S3_REGION":   "hel1",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
}

func TestStackTargetServiceMapNamesEveryReplicaUnit(t *testing.T) {
	m, edges := stackTargetTestManifest()
	target, err := buildStackTarget(m, edges)
	if err != nil {
		t.Fatalf("buildStackTarget: %v", err)
	}
	for _, row := range []string{
		"commodore|ops@10.0.0.16|frameworks-commodore.service",
		"foghorn-eu|ops@10.0.0.17|frameworks-foghorn.service",
		"edge|ops@10.0.0.23|frameworks-helmsman.service",
		"edge|ops@10.0.0.23|frameworks-mistserver.service",
		"edge-b|ops@10.0.0.24|frameworks-caddy.service",
	} {
		if !slices.Contains(target.services, row) {
			t.Errorf("service map lacks %q; rows: %v", row, target.services)
		}
	}
	for _, row := range target.services {
		if strings.HasPrefix(row, "skipper|") {
			t.Errorf("disabled service mapped: %q", row)
		}
	}
}

// The controllers go to their own file: every service-map row is an application service whose journal the stack's
// log checks read and whose replicas the scenarios count.
func TestStackTargetListsEveryKafkaControllerOutsideTheServiceMap(t *testing.T) {
	m, edges := stackTargetTestManifest()
	m.Infrastructure.Kafka = &inventory.KafkaConfig{
		Enabled:     true,
		Controllers: []inventory.KafkaController{{Host: "eu-1", ID: 101}, {Host: "eu-2", ID: 102}},
		Regional:    []inventory.RegionalKafkaCluster{{RegionID: "us-east", Controllers: []inventory.KafkaController{{Host: "us-1", ID: 201}}}},
	}
	target, err := buildStackTarget(m, edges)
	if err != nil {
		t.Fatalf("buildStackTarget: %v", err)
	}
	want := []string{
		"ops@10.0.0.17|frameworks-kafka-controller.service",
		"ops@10.0.0.18|frameworks-kafka-controller.service",
		"ops@10.0.0.20|frameworks-kafka-controller.service",
	}
	if !slices.Equal(target.kafkaControllers, want) {
		t.Fatalf("kafka controller rows = %v, want %v", target.kafkaControllers, want)
	}
	for _, row := range target.services {
		if strings.Contains(row, "frameworks-kafka-controller.service") {
			t.Errorf("service map carries the controller row %q", row)
		}
	}
}

// The doctor names a host as the manifest does and the scenarios address it over SSH; hosts.txt pairs the two.
func TestStackTargetNamesEveryHostBesideItsSSHTarget(t *testing.T) {
	m, edges := stackTargetTestManifest()
	target, err := buildStackTarget(m, edges)
	if err != nil {
		t.Fatalf("buildStackTarget: %v", err)
	}
	want := []string{
		"core|ops@10.0.0.16", "eu-1|ops@10.0.0.17", "eu-2|ops@10.0.0.18", "us-1|ops@10.0.0.20",
		"edge-us-node|ops@10.0.0.24", "edge-eu-node|ops@10.0.0.23",
	}
	if !slices.Equal(target.hosts, want) {
		t.Fatalf("host rows = %v, want %v", target.hosts, want)
	}
}

func TestStackTargetAccessMapKeepsCredentialsOnHosts(t *testing.T) {
	m, edges := stackTargetTestManifest()
	target, err := buildStackTarget(m, edges)
	if err != nil {
		t.Fatalf("buildStackTarget: %v", err)
	}
	for _, row := range []string{
		"pg|foghorn_a|ops@10.0.0.17|/etc/frameworks/foghorn.env|ops@10.0.0.16",
		"pg|foghorn_b|ops@10.0.0.20|/etc/frameworks/foghorn.env|ops@10.0.0.16",
		"pg|commodore|ops@10.0.0.16|/etc/frameworks/commodore.env|ops@10.0.0.16",
		"ch|clickhouse|ops@10.0.0.16|/etc/frameworks/periscope-query.env|8123",
	} {
		if !slices.Contains(target.access, row) {
			t.Errorf("access map lacks %q; rows: %v", row, target.access)
		}
	}
}

func TestStackTargetRefusesOneMediaCell(t *testing.T) {
	m, edges := stackTargetTestManifest()
	delete(m.Clusters, "media-us")
	if _, err := buildStackTarget(m, edges); err == nil || !strings.Contains(err.Error(), "two media clusters") {
		t.Fatalf("err = %v, want a two-media-clusters refusal", err)
	}
}

func TestStackTargetOperatorFromBootstrapOverlay(t *testing.T) {
	dir := t.TempDir()
	overlay := `accounts:
  - kind: system_operator
    tenant:
      ref: quartermaster.system_tenant
    users:
      - email: viewer@example.net
        role: member
      - email: operator@example.net
        role: owner
        platform_operator: true
        password_ref:
          env: STACK_TARGET_TEST_PASSWORD
`
	if err := os.WriteFile(filepath.Join(dir, "bootstrap.yaml"), []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STACK_TARGET_TEST_PASSWORD", "s3cret")
	email, password, err := stackTargetOperator(&inventory.Manifest{BootstrapOverlay: "bootstrap.yaml"}, dir, "")
	if err != nil {
		t.Fatalf("stackTargetOperator: %v", err)
	}
	if email != "operator@example.net" || password != "s3cret" {
		t.Fatalf("operator = %q/%q, want operator@example.net/s3cret", email, password)
	}
}

func TestStackTargetS3CredentialsFromCellAEnv(t *testing.T) {
	m, _ := stackTargetTestManifest()
	got := stackTargetS3Credentials(m, map[string]map[string]string{
		"media-eu": {"STORAGE_S3_ACCESS_KEY": "AK", "STORAGE_S3_SECRET_KEY": "SK"},
		"media-us": {"STORAGE_S3_ACCESS_KEY": "other", "STORAGE_S3_SECRET_KEY": "other"},
	})
	want := [][2]string{{"STACK_S3_ACCESS_KEY", "AK"}, {"STACK_S3_SECRET_KEY", "SK"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("credentials = %v, want %v", got, want)
	}
}

func TestRenderStackTargetEnvQuotesForShell(t *testing.T) {
	got := renderStackTargetEnv([][2]string{{"A", "it's"}})
	if got != `A='it'\''s'`+"\n" {
		t.Fatalf("rendered %q", got)
	}
}
