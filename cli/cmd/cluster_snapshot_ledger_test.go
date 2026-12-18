package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/pkg/ssh"
)

func TestSnapshotCollectsCanonicalLedgersAndSkipsAbsentSupportLedgers(t *testing.T) {
	for _, database := range []string{"platform", "support", "denied", "collation"} {
		t.Run(database, func(t *testing.T) {
			dir := t.TempDir()
			client := filepath.Join(dir, "snapshot-psql")
			// The fake exercises the generated shell, including relation discovery
			// and error handling, without reading tenant data or opening a database.
			body := `#!/bin/sh
db=
sql=
while [ "$#" -gt 0 ]; do
  case "$1" in
    -d) db="$2"; shift ;;
    -c) sql="$2"; shift ;;
  esac
  shift
done
[ "$db" != collation ] || echo 'WARNING:  database "collation" has a collation version mismatch' >&2
case "$sql" in
  *pg_catalog.pg_class*)
    [ "$db" != denied ] || { echo 'permission denied for relation discovery'; exit 1; }
    [ "$db" != support ] || exit 0
    [ "$db" != collation ] || exit 0
    case "$sql" in
      *"'_data_migrations'"*) echo 'commodore._data_migrations' ;;
      *"'_migrations'"*) echo 'commodore._migrations' ;;
      *) echo 'unexpected ledger discovery'; exit 1 ;;
    esac ;;
  *'FROM commodore._data_migrations'*) echo 'required_data_migration|completed' ;;
  *'FROM commodore._migrations'*) echo 'v0.3.15|postdeploy|1|checksum' ;;
  *'FROM data_migrations'*|*'FROM _migrations'*) echo 'ERROR: relation does not exist'; exit 1 ;;
  *'checksum FROM '*|*'updated_at FROM '*) echo 'ERROR: relation does not exist' >&2; exit 1 ;;
  *) echo 'metadata' ;;
esac
`
			if err := os.WriteFile(client, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			script := postgresSnapshotScript(postgresSnapshotTarget{Binary: client, User: "fixture", Port: 5432, Databases: []string{database}})
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			output, err := cmd.CombinedOutput()
			if database == "denied" {
				if err == nil || !strings.Contains(string(output), "permission denied") {
					t.Fatalf("unreadable ledger discovery was reported successful: err=%v output=%s", err, output)
				}
				return
			}
			if err != nil || strings.Contains(string(output), "ERROR:") {
				t.Fatalf("snapshot ledger collection failed: %v\n%s", err, output)
			}
			if database == "platform" && !strings.Contains(string(output), "required_data_migration|completed") {
				t.Fatalf("canonical schema-qualified data migration was not collected:\n%s", output)
			}
			if (database == "support" || database == "collation") && !strings.Contains(string(output), "not present") {
				t.Fatalf("absent support ledgers were not identified:\n%s", output)
			}
		})
	}
}

func TestSnapshotKeepsFailedRemoteOutputAndNamesTheFailedSection(t *testing.T) {
	dir := t.TempDir()
	client := filepath.Join(dir, "snapshot-psql")
	body := `#!/bin/sh
sql=
while [ "$#" -gt 0 ]; do
  [ "$1" != -c ] || { sql="$2"; shift; }
  shift
done
case "$sql" in
  *pg_catalog.pg_class*) echo 'ERROR:  permission denied for table pg_class' >&2; exit 1 ;;
  *) echo 'metadata' ;;
esac
`
	if err := os.WriteFile(client, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	target := postgresSnapshotTarget{Name: "support", Binary: client, User: "fixture", Port: 5432, Databases: []string{"chatwoot"}}
	err := collectPostgresSnapshotTarget(context.Background(), ssh.NewLocalRunner(""), target, dir)
	if err == nil {
		t.Fatal("failed ledger discovery was reported successful")
	}
	for _, want := range []string{"postgres support", "exited 1", "chatwoot:migration ledger discovery", "permission denied for table pg_class"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("snapshot error %q does not say %q", err, want)
		}
	}
	written, readErr := os.ReadFile(filepath.Join(dir, "postgres-support.txt"))
	if readErr != nil {
		t.Fatalf("output of the failed remote snapshot was discarded: %v", readErr)
	}
	if !strings.Contains(string(written), "migration ledger discovery failed") || !strings.Contains(string(written), "metadata") {
		t.Fatalf("snapshot file lacks the section output:\n%s", written)
	}
}
