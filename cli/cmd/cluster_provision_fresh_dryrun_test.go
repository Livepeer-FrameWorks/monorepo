package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/internal/mesh"
	"frameworks/cli/pkg/inventory"

	fwv "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
)

const freshProvisionKafkaRoot = "KAFKA_SCRAM_ROOT_SECRET=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestFreshClusterProvisionDryRun drives `cluster provision --dry-run` end to end for a new production cluster with
// every platform service, Yugabyte, ClickHouse and Kafka: no service runs anywhere yet, and the release is the one the
// catalog installs. The dry run must plan every task, pass every preflight a live run passes, and deploy nothing.
func TestFreshClusterProvisionDryRun(t *testing.T) {
	_, target := pendingCatalogRelease(t)
	out, deploys, err := runFreshProvisionDryRun(t, target, freshProvisionKafkaRoot)
	if err != nil {
		t.Fatalf("fresh provision dry run: %v\n%s", err, out)
	}
	if deploys != 0 {
		t.Errorf("dry run deployed %d services", deploys)
	}
	text := out.String()
	for _, want := range []string{"Platform release: " + target, "Dry-run complete."} {
		if !strings.Contains(text, want) {
			t.Errorf("dry run output lacks %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "would fail") {
		t.Errorf("dry run reports a task the live run would fail\n%s", text)
	}
	for _, task := range []string{"privateer-mesh-central-eu-1", "yugabyte-node-1", "clickhouse-node-1", "kafka-broker-1", "quartermaster", "purser", "commodore", "periscope-metering", "foghorn", "bridge"} {
		if !strings.Contains(text, "    - "+task+" (") {
			t.Errorf("dry run plan lacks task %s\n%s", task, text)
		}
	}
}

// TestFreshClusterProvisionDryRunRequiresKafkaRoot pins that a new cluster whose shared env lacks the Kafka SASL root
// fails the dry run: the live run renders the brokers enforced, so it would deploy the mesh and then fail at the first
// Kafka task.
func TestFreshClusterProvisionDryRunRequiresKafkaRoot(t *testing.T) {
	_, target := pendingCatalogRelease(t)
	out, deploys, err := runFreshProvisionDryRun(t, target)
	if err == nil || !strings.Contains(err.Error(), "KAFKA_SCRAM_ROOT_SECRET") {
		t.Fatalf("err = %v, want the missing Kafka root refused\n%s", err, out)
	}
	if deploys != 0 {
		t.Errorf("dry run deployed %d services", deploys)
	}
}

func runFreshProvisionDryRun(t *testing.T, target string, extraSecrets ...string) (*bytes.Buffer, int, error) {
	t.Helper()
	fleet := installRollbackHarness(t, map[string]string{})
	fwv.Version = target
	secrets := append([]string{"LISTMONK_ADMIN_USER=listmonk-admin", "LISTMONK_ADMIN_PASSWORD=test-listmonk-pass"}, extraSecrets...)
	manifest := contractProductionManifest(t, secrets...)
	manifest.Type = "cluster"
	manifest.Infrastructure.Redis = &inventory.RedisConfig{Enabled: true, Mode: "docker", Instances: []inventory.RedisInstance{
		{Name: "chatwoot", Host: "central-eu-1", Port: 6380},
	}}
	manifest.WireGuard = &inventory.WireGuardConfig{Enabled: true, MeshCIDR: "10.88.0.0/16"}
	ip := 10
	for name, host := range manifest.Hosts {
		privateKey, publicKey, err := mesh.GenerateKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		host.Name = name
		host.WireguardIP = fmt.Sprintf("10.88.0.%d", ip)
		host.WireguardPublicKey, host.WireguardPrivateKey, host.WireguardPort = publicKey, privateKey, 51820
		manifest.Hosts[name] = host
		ip++
	}
	rc := resolvedClusterWithEnv(manifest, testLoadSharedEnv(t, manifest))
	rc.ManifestPath = filepath.Join(t.TempDir(), "cluster.yaml")
	rc.ReleaseRepos = []string{freshProvisionReleaseRepo(t, target, schemaServiceIDs(t))}

	cmd := newClusterProvisionCmd()
	out := rollbackCommand(cmd)
	err := runProvision(cmd, rc, "all", target, true, false, false, false)
	return out, len(fleet.deploys), err
}

// freshProvisionReleaseRepo writes release metadata that publishes an image for every service the config schema knows.
func freshProvisionReleaseRepo(t *testing.T, version string, services []string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "platform_version: %s\nservices:\n", version)
	for _, service := range services {
		fmt.Fprintf(&body, "  - name: %s\n    service_version: %s\n    image: example.test/%s\n    digest: sha256:%s\n", service, version, service, strings.Repeat("a", 64))
	}
	if err := os.WriteFile(filepath.Join(repo, "releases", version+".yaml"), []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo
}
