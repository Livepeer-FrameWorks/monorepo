package cmd

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
)

func TestLogsSnapshotScriptIncludesPrivateerAndRedisDiagnostics(t *testing.T) {
	script := logsSnapshotScript(logsSnapshotOptions{Since: "1 hour ago", Tail: 100})
	for _, want := range []string{
		"== privateer sync diagnostics ==",
		"EnvironmentFiles",
		"SYNC_TIMEOUT",
		"SyncMesh|sync infrastructure",
		"http://127.0.0.1:18012/health",
		"== durable trigger WAL diagnostics ==",
		"HELMSMAN_MANAGEMENT_PORT=18017",
		"http://127.0.0.1:${HELMSMAN_MANAGEMENT_PORT}/triggers/wal",
		"trigger ack failure context",
		"== telemetry remote write diagnostics ==",
		"/etc/vmauth/config.yml",
		"VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD",
		"vmagent_remotewrite",
		"backend failure context",
		"all the [0-9]+ backends",
		"== redis sentinel diagnostics ==",
		"frameworks-redis-*sentinel*.service",
		"redis-cli -p \"$port\" SENTINEL masters",
		"== pki service certificate pairs ==",
		"validity=\"expired\"",
		"validity=\"expiring_within_36h\"",
		"-checkend 129600",
		"not_after=",
		"== yugabyte master consensus diagnostics ==",
		"yb-master.service",
		"list_all_masters",
		"dump_masters_state CONSOLE",
		"^Current raft config:",
		"/api/v1/health-check",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("snapshot script missing %q", want)
		}
	}
	// The trigger WAL routes live only on Helmsman's management listener.
	if strings.Contains(script, ":18007/triggers/wal") {
		t.Fatal("snapshot script reads the trigger WAL from Helmsman's data-plane port")
	}
}

// logsTestTargets is a three-host service whose middle host is unreachable.
func logsTestTargets() []logTarget {
	var targets []logTarget
	for i, name := range []string{"regional-eu-1", "regional-us-1", "regional-ap-1"} {
		targets = append(targets, logTarget{
			ServiceName: "periscope-ingest",
			DeployName:  "periscope-ingest",
			HostName:    name,
			Host:        inventory.Host{Name: name, ExternalIP: fmt.Sprintf("192.0.2.%d", i+1), User: "root"},
		})
	}
	return targets
}

func logsTestHostIO(unreachable map[string]bool) logsHostIO {
	return logsHostIO{
		detect: func(_ context.Context, host inventory.Host, deployName string) (*detect.ServiceState, error) {
			if unreachable[host.Name] {
				return nil, fmt.Errorf("inspect %s inventory on %s: ssh frameworks-%s: exited 255: ssh: connect to host %s port 22: Operation timed out", deployName, host.Name, host.Name, host.ExternalIP)
			}
			return &detect.ServiceState{Exists: true, Mode: "native"}, nil
		},
		runnerFor: replyRunnerFor(func(host, _ string) (string, int) {
			return "log line from " + host, 0
		}, nil),
	}
}

func TestFetchLogsReportsAnUnreachableHostAndPrintsTheOthers(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := fetchLogs(context.Background(), &stdout, &stderr, "periscope-ingest", logsTestTargets(), 3000, logsTestHostIO(map[string]bool{"regional-eu-1": true}))
	out := stdout.String()
	for _, want := range []string{
		"== regional-eu-1 (192.0.2.1) ==\n",
		"regional-eu-1: failed to detect service:",
		"Operation timed out",
		"== regional-us-1 (192.0.2.2) ==\nlog line from regional-us-1\n",
		"== regional-ap-1 (192.0.2.3) ==\nlog line from regional-ap-1\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("logs output missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "Operation timed out") > strings.Index(out, "== regional-us-1") {
		t.Fatalf("the unreachable host's error is not under its own header:\n%s", out)
	}
	if err == nil || !strings.Contains(err.Error(), "1 of 3 host(s) failed: regional-eu-1") {
		t.Fatalf("err = %v, want a summary naming the failed host", err)
	}
}

func TestFetchLogsFailsWhenEveryHostFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	all := map[string]bool{"regional-eu-1": true, "regional-us-1": true, "regional-ap-1": true}
	err := fetchLogs(context.Background(), &stdout, &stderr, "periscope-ingest", logsTestTargets(), 50, logsTestHostIO(all))
	if err == nil || !strings.Contains(err.Error(), "every host (3/3)") {
		t.Fatalf("err = %v, want every host reported failed", err)
	}
	if strings.Count(stdout.String(), "failed to detect service") != 3 {
		t.Fatalf("each host's error belongs under its header:\n%s", stdout.String())
	}
}
