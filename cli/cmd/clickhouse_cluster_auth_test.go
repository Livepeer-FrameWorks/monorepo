package cmd

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// fakeClickHouseHosts answers the survey from each host's credential state and
// records activations.
type fakeClickHouseHosts struct {
	mu        sync.Mutex
	states    map[string]string // ExternalIP -> active|inactive|absent|unstaged
	activated []string
}

func (f *fakeClickHouseHosts) Run(_ context.Context, cfg *ssh.ConnectionConfig, command string) (*ssh.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.states[cfg.Address]
	if !ok {
		state = "active"
	}
	if strings.Contains(command, "install -o clickhouse") {
		switch state {
		case "active":
			return &ssh.CommandResult{Stdout: "clickhouse-auth already active\n"}, nil
		case "unstaged":
			return &ssh.CommandResult{Stdout: "clickhouse-auth not staged\n", ExitCode: 3}, nil
		}
		f.activated = append(f.activated, cfg.Address)
		f.states[cfg.Address] = "active"
		return &ssh.CommandResult{Stdout: "clickhouse-auth activated\n"}, nil
	}
	if state == "unstaged" {
		state = "inactive"
	}
	return &ssh.CommandResult{Stdout: "clickhouse-auth " + state + "\n"}, nil
}

func clickhouseAuthTestManifest(hosts ...string) *inventory.Manifest {
	manifest := &inventory.Manifest{Hosts: map[string]inventory.Host{}}
	ch := &inventory.ClickHouseConfig{Enabled: true}
	for _, name := range hosts {
		manifest.Hosts[name] = inventory.Host{Name: name, ExternalIP: name}
		ch.Nodes = append(ch.Nodes, inventory.ClickHouseNode{Host: name})
	}
	manifest.Infrastructure.ClickHouse = ch
	return manifest
}

func TestSurveyClickHouseClusterAuthStagesWhileAnyInstalledServerIsInactive(t *testing.T) {
	for _, c := range []struct {
		name   string
		states map[string]string
		want   string
	}{
		{"fresh cluster", map[string]string{"a": "absent", "b": "absent"}, provisioner.ClickHouseAuthEnforced},
		{"every server active", map[string]string{"a": "active", "b": "active"}, provisioner.ClickHouseAuthEnforced},
		{"new node joins an active cluster", map[string]string{"a": "active", "b": "absent"}, provisioner.ClickHouseAuthEnforced},
		{"existing cluster without credentials", map[string]string{"a": "inactive", "b": "inactive"}, provisioner.ClickHouseAuthStaged},
		{"activation stopped part way", map[string]string{"a": "active", "b": "inactive"}, provisioner.ClickHouseAuthStaged},
	} {
		t.Run(c.name, func(t *testing.T) {
			runner := &fakeClickHouseHosts{states: c.states}
			got, err := surveyClickHouseClusterAuth(context.Background(), runner, clickhouseAuthTestManifest("a", "b"))
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("stage = %q, want %q", got, c.want)
			}
		})
	}
}

func TestEnforceStagedClickHouseAuthActivatesEveryInactiveServerBeforeEnforcing(t *testing.T) {
	clickhouseAuthReloadWait = time.Millisecond
	t.Cleanup(func() { clickhouseAuthReloadWait = 15 * time.Second })
	runner := &fakeClickHouseHosts{states: map[string]string{"a": "inactive", "b": "active", "c": "inactive"}}
	manifest := clickhouseAuthTestManifest("a", "b", "c")
	runtimeData := map[string]any{clickhouseAuthStageKey: provisioner.ClickHouseAuthStaged}
	tasks := []*orchestrator.Task{{Type: "clickhouse", Host: "a"}, {Type: "kafka", Host: "a"}, {Type: "clickhouse", Host: "b"}, {Type: "clickhouse", Host: "c"}}
	var enforced []string
	err := enforceStagedClickHouseAuth(context.Background(), io.Discard, tasks, func(task *orchestrator.Task) error {
		if len(runner.activated) != 2 {
			t.Fatalf("enforcing %s before every inactive server activated (%v)", task.Host, runner.activated)
		}
		if runtimeData[clickhouseAuthStageKey] != provisioner.ClickHouseAuthEnforced {
			t.Fatal("enforcing pass renders the staged stage")
		}
		enforced = append(enforced, task.Host)
		return nil
	}, runner, manifest, runtimeData)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(enforced, ",") != "a,b,c" {
		t.Fatalf("enforced %v, want every ClickHouse task in order", enforced)
	}
}

// An existing cluster converges staged, activates every server at once, then
// converges again to enforce; the second pass is gated like the first.
func TestReleaseClickHouseConvergenceStagesActivatesThenEnforces(t *testing.T) {
	clickhouseAuthReloadWait = time.Millisecond
	t.Cleanup(func() { clickhouseAuthReloadWait = 15 * time.Second })
	ch := &fakeClickHouse{log: &serviceEventLog{}}
	auth := &fakeClickHouseHosts{states: map[string]string{"10.0.0.1": "inactive"}}
	fake := &serviceReleaseProvisioner{log: ch.log}
	run := runServiceConvergence(t, clickhouseReleaseManifest(), fake, &releaseServiceOps{clickhouse: ch, clickhouseAuth: auth}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	provisions := 0
	for _, event := range run.events {
		if event == "provision:clickhouse:ch-1" {
			provisions++
		}
	}
	if provisions != 2 || len(auth.activated) != 1 {
		t.Fatalf("events %v, activations %v; want a staged pass, one activation and an enforcing pass", run.events, auth.activated)
	}
	if !strings.Contains(run.out, "Activating the ClickHouse Keeper identity and interserver credentials on ch-1") {
		t.Fatalf("output:\n%s", run.out)
	}
}

func TestActivateClickHouseClusterAuthRefusesUnstagedServer(t *testing.T) {
	clickhouseAuthReloadWait = time.Millisecond
	t.Cleanup(func() { clickhouseAuthReloadWait = 15 * time.Second })
	runner := &fakeClickHouseHosts{states: map[string]string{"a": "inactive", "b": "unstaged"}}
	err := activateClickHouseClusterAuth(context.Background(), runner, clickhouseAuthTestManifest("a", "b"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not staged") {
		t.Fatalf("err = %v, want a refusal for the server without staged credentials", err)
	}
}
