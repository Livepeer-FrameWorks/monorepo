package cmd

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
)

// dependencyReleaseManifest runs vmagent on obs-1 and obs-2, vmalert and
// vmauth on obs-1, and nginx on edge-1 and edge-2.
func dependencyReleaseManifest() *inventory.Manifest {
	hosts := map[string]inventory.Host{}
	for _, name := range []string{"obs-1", "obs-2", "edge-1", "edge-2"} {
		hosts[name] = serviceHost(name)
	}
	return &inventory.Manifest{
		Profile: "dev",
		Hosts:   hosts,
		Observability: map[string]inventory.ServiceConfig{
			"vmagent": {Enabled: true, Mode: "native", Hosts: []string{"obs-1", "obs-2"}},
			"vmalert": {Enabled: true, Mode: "native", Host: "obs-1"},
			"vmauth":  {Enabled: true, Mode: "native", Host: "obs-1"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Mode: "native", Hosts: []string{"edge-1", "edge-2"}},
		},
	}
}

func dependencyEvents(events []string) []string {
	var provisions []string
	for _, event := range events {
		if strings.HasPrefix(event, "provision:") {
			provisions = append(provisions, strings.TrimPrefix(event, "provision:"))
		}
	}
	return provisions
}

func TestReleaseDependencyConvergenceConvergesTheFirstHostFirstInTypeOrder(t *testing.T) {
	log := &serviceEventLog{}
	fake := &serviceReleaseProvisioner{log: log, converged: map[string]bool{"vmagent:obs-2": true}}
	run := runServiceConvergence(t, dependencyReleaseManifest(), fake, &releaseServiceOps{}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	want := []string{"vmagent:obs-1", "vmauth:obs-1", "vmalert:obs-1", "nginx:edge-1", "nginx:edge-2"}
	if got := dependencyEvents(run.events); !slices.Equal(got, want) {
		t.Fatalf("converged %v, want %v", got, want)
	}
}

func TestReleaseDependencyConvergenceStopsAtTheFirstFailedHost(t *testing.T) {
	log := &serviceEventLog{}
	fake := &serviceReleaseProvisioner{log: log, failing: map[string]bool{"nginx:edge-1": true}}
	run := runServiceConvergence(t, dependencyReleaseManifest(), fake, &releaseServiceOps{}, false)
	if run.err == nil || !strings.Contains(run.err.Error(), "proxies: nginx: canary wave failed: edge-1: ") || !strings.Contains(run.err.Error(), "not started (untouched): edge-2") {
		t.Fatalf("err = %v, want the nginx failure on edge-1", run.err)
	}
	if slices.Contains(dependencyEvents(run.events), "nginx:edge-2") {
		t.Fatalf("edge-2 changed after edge-1 failed: %v", run.events)
	}
}

func TestReleaseDependencyConvergenceDryRunChangesNothing(t *testing.T) {
	log := &serviceEventLog{}
	fake := &serviceReleaseProvisioner{log: log}
	run := runServiceConvergence(t, dependencyReleaseManifest(), fake, &releaseServiceOps{}, true)
	if run.err != nil || len(run.events) != 0 || strings.Count(run.out, "[DRY-RUN] would converge") != 6 {
		t.Fatalf("dry-run: err %v, events %v, output:\n%s", run.err, run.events, run.out)
	}
}

// Compose dependencies converge one host at a time after the agents and proxies.
func TestReleaseComposeDependencyConvergence(t *testing.T) {
	manifest := dependencyReleaseManifest()
	manifest.Hosts["app-1"] = serviceHost("app-1")
	manifest.Hosts["app-2"] = serviceHost("app-2")
	manifest.Observability["grafana"] = inventory.ServiceConfig{Enabled: true, Mode: "docker", Hosts: []string{"app-1", "app-2"}}
	manifest.Observability["metabase"] = inventory.ServiceConfig{Enabled: true, Mode: "docker", Host: "app-2"}

	log := &serviceEventLog{}
	fake := &serviceReleaseProvisioner{log: log, converged: map[string]bool{"grafana:app-1": true}, failing: map[string]bool{"metabase:app-2": true}}
	run := runServiceConvergence(t, manifest, fake, &releaseServiceOps{}, false)
	if run.err == nil || !strings.Contains(run.err.Error(), "compose dependencies: metabase on app-2") {
		t.Fatalf("err = %v, want the metabase failure", run.err)
	}
	got := dependencyEvents(run.events)
	want := []string{"vmagent:obs-1", "vmagent:obs-2", "vmauth:obs-1", "vmalert:obs-1", "nginx:edge-1", "nginx:edge-2", "metabase:app-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("converged %v, want %v", got, want)
	}

	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var out bytes.Buffer
	writeReleaseHostConvergencePlan(&out, "1. pre-upgrade host convergence", manifest, planReleaseHostConvergence(plan, manifest), "")
	if !strings.Contains(out.String(), "· compose dependencies (compose up with the rendered config), one host at a time: metabase@app-2 -> grafana@app-1 -> grafana@app-2") {
		t.Fatalf("plan output:\n%s", out.String())
	}
}

func TestReleaseDependencyConvergencePlanLines(t *testing.T) {
	manifest := dependencyReleaseManifest()
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var out bytes.Buffer
	writeReleaseHostConvergencePlan(&out, "1. pre-upgrade host convergence", manifest, planReleaseHostConvergence(plan, manifest), "")
	for _, line := range []string{
		"· vmagent, vmauth and vmalert, then Alertmanager and VictoriaMetrics, so callers present credentials before the servers require them (configs validated, then reloaded; a changed unit restarts), one type after the other, each on its first host alone, then on its other hosts together: vmagent on obs-1, obs-2 -> vmauth on obs-1 -> vmalert on obs-1",
		"· control-plane nginx and caddy (config tested, then reloaded), one type after the other, each on its first host alone, then one host per cluster at a time: nginx on edge-1, edge-2",
	} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("plan output missing %q:\n%s", line, out.String())
		}
	}
}

// A release changes the roles of VictoriaMetrics, Alertmanager, and support
// PostgreSQL instances too (their listener binds, their pinned artifacts), so
// release apply converges them: named PostgreSQL instances right after the
// primary database (which the service database step owns, so it is not here),
// VictoriaMetrics and Alertmanager before the agents that depend on them.
func TestReleaseConvergenceIncludesMetricsStoreAlertmanagerAndPostgresInstances(t *testing.T) {
	manifest := dependencyReleaseManifest()
	manifest.Observability["victoriametrics"] = inventory.ServiceConfig{Enabled: true, Mode: "native", Host: "obs-1"}
	manifest.Observability["alertmanager"] = inventory.ServiceConfig{Enabled: true, Mode: "native", Host: "obs-1", Config: map[string]string{
		"LOOKOUT_ALERTMANAGER_TOKEN": "t", "ALERTMANAGER_HEARTBEAT_URL": "https://heartbeat.test", "ALERTMANAGER_EMAIL_TO": "ops@example.test",
		"SMTP_HOST": "smtp.example.test", "SMTP_PORT": "587", "FROM_EMAIL": "alerts@example.test",
	}}
	for key, value := range metricsAuthSharedEnv(t) {
		manifest.Observability["alertmanager"].Config[key] = value
	}
	manifest.Infrastructure.Postgres = &inventory.PostgresConfig{
		Enabled: true, Engine: "postgres", Host: "obs-2", Port: 5432,
		Instances: []inventory.PostgresInstance{{Name: "support", Host: "obs-2", Port: 5433}},
	}
	log := &serviceEventLog{}
	fake := &serviceReleaseProvisioner{log: log, converged: map[string]bool{}}
	run := runServiceConvergence(t, manifest, fake, &releaseServiceOps{}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	got := dependencyEvents(run.events)
	want := []string{"postgres:obs-2", "vmagent:obs-1", "vmagent:obs-2", "vmauth:obs-1", "vmalert:obs-1", "alertmanager:obs-1", "victoriametrics:obs-1", "nginx:edge-1", "nginx:edge-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("converged %v, want %v", got, want)
	}
}

// overlapRecorder records which role runs were in progress together. Every run
// lasts long enough for the runs its wave starts with it to overlap.
type overlapRecorder struct {
	mu      sync.Mutex
	running map[string]bool
	with    map[string]map[string]bool
}

func (r *overlapRecorder) run(key string, _ provisioner.ServiceConfig) {
	r.mu.Lock()
	if r.running == nil {
		r.running, r.with = map[string]bool{}, map[string]map[string]bool{}
	}
	r.with[key] = map[string]bool{}
	for other := range r.running {
		r.with[key][other] = true
		r.with[other][key] = true
	}
	r.running[key] = true
	r.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	delete(r.running, key)
	r.mu.Unlock()
}

// The proxies of different clusters converge at the same time, those of one
// cluster never do, and the first proxy converges alone. The agents converge
// together after the first, and one type is done before the next starts.
func TestReleaseDependencyConvergenceRunsHostsInWaves(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "dev", Hosts: map[string]inventory.Host{}}
	var hosts []string
	for _, name := range []string{"core-1", "eu-1", "eu-2", "us-1", "us-2"} {
		host := serviceHost(name)
		host.Cluster, _, _ = strings.Cut(name, "-")
		manifest.Hosts[name] = host
		hosts = append(hosts, name)
	}
	manifest.Observability = map[string]inventory.ServiceConfig{
		"vmagent": {Enabled: true, Mode: "native", Hosts: hosts},
		"vmauth":  {Enabled: true, Mode: "native", Hosts: hosts},
	}
	manifest.Interfaces = map[string]inventory.ServiceConfig{"nginx": {Enabled: true, Mode: "native", Hosts: hosts}}

	recorder := &overlapRecorder{}
	fake := &serviceReleaseProvisioner{log: &serviceEventLog{}, rendered: recorder.run}
	run := runServiceConvergence(t, manifest, fake, &releaseServiceOps{}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	got := dependencyEvents(run.events)
	if len(got) != 15 {
		t.Fatalf("converged %v, want 5 hosts of 3 types", got)
	}
	for i, wantType := range []string{"vmagent", "vmauth", "nginx"} {
		for _, key := range got[i*5 : i*5+5] {
			if !strings.HasPrefix(key, wantType+":") {
				t.Fatalf("%s converged among the %s hosts: %v", key, wantType, got)
			}
		}
		first := got[i*5]
		if first != wantType+":core-1" || len(recorder.with[first]) != 0 {
			t.Fatalf("first %s run was %s, together with %v; want core-1 alone", wantType, first, recorder.with[first])
		}
	}
	for _, pair := range [][2]string{{"nginx:eu-1", "nginx:us-1"}, {"nginx:eu-2", "nginx:us-2"}, {"vmauth:eu-1", "vmauth:eu-2"}, {"vmagent:eu-1", "vmagent:us-2"}} {
		if !recorder.with[pair[0]][pair[1]] {
			t.Errorf("%s and %s did not converge at the same time", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"nginx:eu-1", "nginx:eu-2"}, {"nginx:us-1", "nginx:us-2"}} {
		if recorder.with[pair[0]][pair[1]] {
			t.Errorf("%s and %s of one cluster converged at the same time", pair[0], pair[1])
		}
	}
}
