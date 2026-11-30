//go:build schema_verify

package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/ssh"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	_ "github.com/lib/pq"
	"github.com/spf13/cobra"
)

// TestOwnershipDiagnoseRealPG runs the command's real script and queries on
// the current Quartermaster baseline and on the latest release's.
func TestOwnershipDiagnoseRealPG(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not available")
	}
	t.Run("current baseline", func(t *testing.T) {
		schema, err := dbsql.Content.ReadFile("schema/quartermaster.sql")
		if err != nil {
			t.Fatal(err)
		}
		testOwnershipDiagnoseRealPG(t, docker, string(schema))
	})
	t.Run("latest release baseline", func(t *testing.T) {
		tag := strings.TrimSpace(os.Getenv("FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG"))
		if tag == "" {
			if os.Getenv("CI") != "" {
				t.Fatal("FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG is unset in CI")
			}
			t.Skip("FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG is unset")
		}
		if err := releases.ValidateVersion(tag); err != nil || releases.BaseVersion(tag) != tag {
			t.Fatalf("FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG must be a final vX.Y.Z tag, got %q", tag)
		}
		schema, err := exec.Command("git", "show", tag+":pkg/database/sql/schema/quartermaster.sql").CombinedOutput()
		if err != nil {
			t.Fatalf("read the %s baseline: %v\n%s", tag, err, schema)
		}
		testOwnershipDiagnoseRealPG(t, docker, string(schema))
	})
}

func testOwnershipDiagnoseRealPG(t *testing.T, docker, schema string) {
	name := fmt.Sprintf("fw-cli-ownership-realpg-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, runErr := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); runErr != nil {
		t.Fatalf("docker run: %v\n%s", runErr, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	open := func(database string) *sql.DB {
		t.Helper()
		db, openErr := sql.Open("postgres", fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/%s?sslmode=disable", port, database))
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	admin := open("postgres")
	if err := dockerpg.WaitReady(admin, name); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE DATABASE quartermaster`); err != nil {
		t.Fatal(err)
	}
	db := open("quartermaster")
	mustExec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(schema)

	bin := t.TempDir()
	wrapper := "#!/bin/sh\nexec " + ssh.ShellQuote(docker) + " exec -i " + ssh.ShellQuote(name) + " psql \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "psql"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	pool := ssh.NewPool(10*time.Second, "")
	t.Cleanup(func() { pool.Close() })
	run := func() (ownershipReport, string, error) {
		t.Helper()
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		runErr := runOwnershipDiagnose(t.Context(), cmd, &resolvedCluster{Manifest: postExpandReportManifest()}, pool, true)
		var report ownershipReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("decode report: %v (command error: %v)\n%s", err, runErr, out.String())
		}
		return report, out.String(), runErr
	}

	// An empty database must not look clean.
	report, raw, err := run()
	if err == nil || report.Clusters.Status != ownershipIncomplete || report.Nodes.Status != ownershipFailed {
		t.Fatalf("empty database: err=%v\n%s", err, raw)
	}

	mustExec(`INSERT INTO quartermaster.tenants (id, name) VALUES
		('` + ownershipTestSystem + `', 'system'), ('` + ownershipTestCustomer + `', 'customer'), ('` + ownershipTestOther + `', 'other');
		INSERT INTO quartermaster.bootstrap_tenant_aliases (alias, tenant_id) VALUES ('frameworks', '` + ownershipTestSystem + `');
		INSERT INTO quartermaster.infrastructure_clusters
			(cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, is_active, is_platform_official, allow_private_pull_sources)
		VALUES
			('official', 'official', 'edge', 'https://official.example', '` + ownershipTestSystem + `', 'platform_official', TRUE, TRUE, FALSE),
			('customer', 'customer', 'edge', 'https://customer.example', '` + ownershipTestCustomer + `', 'tenant_private', TRUE, FALSE, TRUE),
			('conflict', 'conflict', 'edge', 'https://conflict.example', '` + ownershipTestCustomer + `', 'tenant_private', FALSE, TRUE, TRUE),
			('classless', 'classless', 'edge', 'https://classless.example', NULL, NULL, NULL, NULL, FALSE);
		INSERT INTO quartermaster.infrastructure_nodes
			(node_id, cluster_id, node_name, node_type, status, enrollment_origin, wireguard_ip, wireguard_public_key)
		VALUES
			('official-core', 'official', 'official-core', 'core', 'active', 'gitops_seed', '10.200.0.1', 'private-marker-a'),
			('clean-edge', 'customer', 'clean-edge', 'edge', 'active', 'runtime_enrolled', NULL, NULL),
			('mesh-core', 'customer', 'mesh-core', 'core', 'active', 'runtime_enrolled', '10.200.0.2', 'private-marker-b'),
			('gone-edge', 'customer', 'gone-edge', 'edge', 'evicted', 'runtime_enrolled', NULL, NULL);
		INSERT INTO quartermaster.node_fingerprints
			(node_id, tenant_id, fingerprint_machine_sha256, node_identity_public_key_ed25519, seen_ips)
		VALUES
			('clean-edge', '` + ownershipTestCustomer + `', 'private-marker-c', decode(repeat('01', 32), 'hex'), '{10.200.0.3}'),
			('gone-edge', '` + ownershipTestOther + `', 'private-marker-d', decode(repeat('02', 32), 'hex'), '{10.200.0.4}')`)

	report, raw, err = run()
	if err == nil || report.Clusters.Status != ownershipChecked || report.Nodes.Status != ownershipChecked || report.Errors != 1 {
		t.Fatalf("seeded database: err=%v\n%s", err, raw)
	}
	if len(report.Clusters.Items) != 4 || report.Nodes.AllNodes != 4 || report.Nodes.Total != 3 {
		t.Fatalf("rows: clusters=%d nodes=%d candidates=%d", len(report.Clusters.Items), report.Nodes.AllNodes, report.Nodes.Total)
	}
	if len(report.Nodes.Review) != 1 || report.Nodes.Review[0].Facts.NodeID != "mesh-core" ||
		len(report.Nodes.RetiredOrEvicted) != 1 || report.Nodes.RetiredOrEvicted[0].Facts.NodeID != "gone-edge" {
		t.Fatalf("nodes:\n%s", raw)
	}
	for _, item := range report.Clusters.Items {
		if item.Facts.ClusterID == "classless" && (item.Facts.Active || item.OwnerKind != "none" || len(item.Findings) != 1 || item.Findings[0].Code != "edge_without_class") {
			t.Fatalf("cluster without a class: %+v", item)
		}
	}
	for _, private := range []string{"private-marker", "10.200.0.", ownershipTestSystem, ownershipTestCustomer, ownershipTestOther} {
		if strings.Contains(raw, private) {
			t.Fatalf("report prints %q:\n%s", private, raw)
		}
	}

	// A table locked by other work stops the query at its statement timeout.
	lock, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.Exec(`LOCK TABLE quartermaster.node_fingerprints IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	report, raw, err = run()
	if err == nil || report.Clusters.Status != ownershipChecked || report.Nodes.Status != ownershipFailed || !strings.Contains(report.Nodes.Detail, "statement timeout") {
		t.Fatalf("locked table: err=%v\n%s", err, raw)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}

	mustExec(`ALTER TABLE quartermaster.infrastructure_clusters RENAME COLUMN deployment_model TO renamed_model`)
	report, raw, err = run()
	if err == nil || report.Clusters.Status != ownershipFailed || !strings.Contains(report.Clusters.Detail, "deployment_model") || report.Nodes.Status != ownershipChecked {
		t.Fatalf("missing column: err=%v\n%s", err, raw)
	}
}
