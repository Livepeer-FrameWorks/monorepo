package cmd

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func collationDoctorManifest() *inventory.Manifest {
	return &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"yuga-1":  {Name: "yuga-1", ExternalIP: "192.0.2.11"},
			"yuga-2":  {Name: "yuga-2", ExternalIP: "192.0.2.12"},
			"central": {Name: "central", ExternalIP: "192.0.2.1"},
		},
		Infrastructure: inventory.InfrastructureConfig{Postgres: &inventory.PostgresConfig{
			Enabled: true,
			Engine:  "yugabyte",
			Nodes:   []inventory.PostgresNode{{Host: "yuga-1"}, {Host: "yuga-2"}},
			Instances: []inventory.PostgresInstance{
				{Name: "support", Host: "central"},
				{Name: "analytics", Host: "gone", Port: 5433},
			},
		}},
	}
}

// A YugabyteDB primary and the named PostgreSQL instances beside it are all read, each tserver on its own host
// because every host reports the version of its own collation library.
func TestPostgresCollationTargetsCoverTserversAndInstances(t *testing.T) {
	manifest := collationDoctorManifest()
	targets, missing := postgresCollationTargets(manifest, manifest.Infrastructure.Postgres)
	var got []string
	for _, target := range targets {
		got = append(got, target.Label+":"+target.Host.Name+":"+map[bool]string{true: "ysql", false: "psql"}[target.Yugabyte]+":"+strconv.Itoa(target.Port))
	}
	want := []string{"yugabyte@yuga-1:yuga-1:ysql:5433", "yugabyte@yuga-2:yuga-2:ysql:5433", "support@central:central:psql:5432"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	if len(missing) != 1 || missing[0].Target != "analytics@gone" || !strings.Contains(missing[0].Err, `"gone" not found`) {
		t.Fatalf("an instance on an undefined host must be reported unreadable: %+v", missing)
	}
}

// The check reads a tserver through its node's ysqlsh and a PostgreSQL server as the postgres user, and both answers
// reach the summary.
func TestPostgresCollationSSHQueryReadsBothEngines(t *testing.T) {
	runnerFor := replyRunnerFor(func(host, command string) (string, int) {
		switch {
		case strings.Contains(command, "ysqlsh"):
			if !strings.Contains(command, postgresCollationQuery) {
				return "", 1
			}
			return "@@fw-query 0\n\n@@fw-done 0 0 \n", 0
		case strings.Contains(command, "sudo -u 'postgres'"):
			return "chatwoot|2.43|2.44\nlistmonk|2.44|2.44\n", 0
		}
		return "", 1
	}, nil)
	manifest := collationDoctorManifest()
	manifest.Infrastructure.Postgres.Instances = manifest.Infrastructure.Postgres.Instances[:1]
	targets, _ := postgresCollationTargets(manifest, manifest.Infrastructure.Postgres)
	readings := readPostgresCollations(context.Background(), targets, postgresCollationSSHQuery(runnerFor))
	result, step := summarizePostgresCollations(readings)
	if result.OK || result.Status != "unhealthy" {
		t.Fatalf("drifted support database passed: %+v", result)
	}
	if !strings.Contains(result.Error, "chatwoot on support@central (recorded 2.43, library now 2.44)") || strings.Contains(result.Error, "listmonk on") {
		t.Fatalf("error must name only the drifted database: %s", result.Error)
	}
	if result.Metadata["yugabyte@yuga-1"] != "no versioned collations" || result.Metadata["support@central"] != "chatwoot=2.43->2.44 listmonk=2.44" {
		t.Fatalf("metadata = %v", result.Metadata)
	}
	if !strings.Contains(step.Cmd, `[support@central, database chatwoot] REINDEX DATABASE "chatwoot"; ALTER DATABASE "chatwoot" REFRESH COLLATION VERSION;`) || strings.Contains(step.Cmd, "listmonk") {
		t.Fatalf("remediation = %+v", step)
	}
}

func TestSummarizePostgresCollations(t *testing.T) {
	current := postgresCollationReading{Target: "support@central", Databases: []postgresCollationDatabase{{Name: "metabase", Recorded: "2.44", Actual: "2.44"}}}
	healthy, _ := summarizePostgresCollations([]postgresCollationReading{current, {Target: "yugabyte@yuga-1"}})
	if !healthy.OK || healthy.Status != "healthy" || !strings.Contains(healthy.Message, "1 database(s)") || !strings.Contains(healthy.Message, "2 server(s)") {
		t.Fatalf("matching versions = %+v", healthy)
	}

	// A library that no longer knows the collation reports no version; that is a change too.
	gone := postgresCollationReading{Target: "support@central", Databases: []postgresCollationDatabase{{Name: `odd"name`, Recorded: "153.120", Actual: ""}}}
	vanished, step := summarizePostgresCollations([]postgresCollationReading{gone})
	if vanished.OK || !strings.Contains(vanished.Error, "library now none") || !strings.Contains(step.Cmd, `REINDEX DATABASE "odd""name"`) {
		t.Fatalf("vanished version = %+v step=%+v", vanished, step)
	}

	unread := postgresCollationReading{Target: "yugabyte@yuga-2", Err: "ssh connect yuga-2: refused"}
	partial, step := summarizePostgresCollations([]postgresCollationReading{current, unread})
	if partial.OK || partial.Status != "degraded" || !strings.Contains(partial.Error, "yugabyte@yuga-2: ssh connect yuga-2: refused") || step.Cmd != "frameworks cluster doctor" {
		t.Fatalf("unreadable server = %+v step=%+v, want degraded with the access remediation", partial, step)
	}
}

func TestDoctorRegistersPostgresCollationCheck(t *testing.T) {
	rc := &resolvedCluster{ManifestPath: filepath.Join(t.TempDir(), "cluster.yaml"), Manifest: collationDoctorManifest()}
	for _, section := range doctorSections(rc, nil, nil, "", "", doctorCrashWindow, false) {
		for _, check := range section.checks {
			if check.name != postgresCollationCheckName {
				continue
			}
			outcome := check.run(context.Background())
			if outcome.passed() || outcome.result == nil || len(outcome.steps) == 0 || !strings.Contains(outcome.result.Error, "support@central") {
				t.Fatalf("unreadable servers passed or named nothing: %+v", outcome)
			}
			return
		}
	}
	t.Fatal("cluster doctor does not check collation versions")
}
