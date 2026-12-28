package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/sops/sopstest"
	"frameworks/cli/pkg/ssh"
)

// fakeMetabaseWithDatabase serves the Metabase API `cluster metabase sync`
// calls, with one ClickHouse database whose stored details are details. It
// records every write.
type fakeMetabaseWithDatabase struct {
	mu      sync.Mutex
	details map[string]any
	writes  []string
	dbPuts  []map[string]any
	apiKeys []string
}

func (f *fakeMetabaseWithDatabase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apiKeys = append(f.apiKeys, r.Header.Get("X-API-Key"))
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
	}
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v) //nolint:errcheck // test server
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/database":
		reply(map[string]any{"data": []map[string]any{{"id": 2, "name": "FrameWorks ClickHouse", "engine": "clickhouse"}}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/database/2":
		reply(map[string]any{"id": 2, "name": "FrameWorks ClickHouse", "engine": "clickhouse", "details": f.details})
	case r.Method == http.MethodPut && r.URL.Path == "/api/database/2":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.dbPuts = append(f.dbPuts, body)
		if details, ok := body["details"].(map[string]any); ok {
			stored := map[string]any{}
			for k, v := range details {
				stored[k] = v
			}
			stored["password"] = "**MetabasePass**"
			f.details = stored
		}
		reply(map[string]any{"id": 2})
	case r.Method == http.MethodGet && r.URL.Path == "/api/collection":
		reply([]map[string]any{{"id": 4, "name": "FrameWorks"}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/dashboard":
		reply([]map[string]any{{"id": 9, "name": "FrameWorks Tenants"}, {"id": 10, "name": "FrameWorks Periscope"}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/dashboard/"):
		reply(map[string]any{"id": 9, "dashcards": []any{}})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/dashboard/"):
		reply(map[string]any{"id": 9})
	case r.Method == http.MethodGet && r.URL.Path == "/api/search":
		reply(map[string]any{"data": []any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/api/card":
		reply(map[string]any{"id": 70})
	default:
		http.Error(w, r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// productionDriftedMetabaseDetails is the stored connection of production's
// Metabase database on 2026-12-18 (password left out): it still names
// yuga-eu-1's mesh address, where ClickHouse ran until the manifest moved it.
func productionDriftedMetabaseDetails() map[string]any {
	return map[string]any{
		"ssl": false, "host": "10.88.112.204", "port": 8123, "user": "frameworks_analytics", "dbname": "periscope",
		"password": "**MetabasePass**", "tunnel-enabled": false, "advanced-options": false,
		"enable-multiple-db": false, "destination-database": false, "write-data-connection": false,
	}
}

const metabaseClickHouseManifest = `infrastructure:
  clickhouse:
    enabled: true
    mode: native
    nodes:
      - host: clickhouse-eu-1
        id: 1
    read_endpoint: clickhouse-eu-1
    write_endpoint: clickhouse-eu-1
    port: 9000
    databases: [periscope]
`

// writeMetabaseGitops writes a production manifest that places ClickHouse on
// clickhouse-eu-1, with a SOPS shared env holding the Metabase API key and
// the frameworks_analytics password.
func writeMetabaseGitops(t *testing.T, extraEnv string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "clusters", "production")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ageKey := sopstest.WriteEncryptedDotenv(t, filepath.Join(dir, "production.env"),
		"SERVICE_TOKEN=deployment-service-token\nMETABASE_API_KEY=mb-api-key\n"+extraEnv)
	manifestPath := filepath.Join(dir, "cluster.yaml")
	manifest := "version: \"1\"\ntype: cluster\nprofile: production\nroot_domain: example.test\nenv_files: [production.env]\n" +
		metabaseClickHouseManifest +
		"hosts:\n" +
		"  yuga-eu-1:\n    external_ip: 203.0.113.11\n    user: root\n    wireguard_ip: 10.88.112.204\n" +
		"  clickhouse-eu-1:\n    external_ip: 203.0.113.12\n    user: root\n    wireguard_ip: 10.88.111.139\n"
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return manifestPath, ageKey
}

func runClusterMetabaseSync(t *testing.T, args ...string) (string, error) {
	t.Helper()
	command := NewRootCmd()
	var out strings.Builder
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(append([]string{"cluster", "metabase", "sync"}, args...))
	err := command.Execute()
	return out.String(), err
}

func TestClusterMetabaseSyncPointsClickHouseDatabaseAtManifestHost(t *testing.T) {
	_, _, restore := withTempHomeAndCwd(t)
	defer restore()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	manifestPath, ageKey := writeMetabaseGitops(t, "CLICKHOUSE_ANALYTICS_PASSWORD=analytics-secret\n")
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	out, err := runClusterMetabaseSync(t, "--manifest", manifestPath, "--age-key", ageKey, "--url", srv.URL)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	if len(fake.dbPuts) != 1 {
		t.Fatalf("want one PUT /api/database/2 converging the connection, got %d (writes %v)\n%s", len(fake.dbPuts), fake.writes, out)
	}
	details, _ := fake.dbPuts[0]["details"].(map[string]any)
	want := map[string]any{"host": "clickhouse-eu-1.internal", "port": float64(8123), "user": "frameworks_analytics", "dbname": "periscope", "password": "analytics-secret"}
	for k, v := range want {
		if details[k] != v {
			t.Errorf("details[%q] = %#v, want %#v", k, details[k], v)
		}
	}
	for _, kept := range []string{"ssl", "tunnel-enabled", "advanced-options", "enable-multiple-db", "destination-database", "write-data-connection"} {
		if _, ok := details[kept]; !ok {
			t.Errorf("operator setting %q dropped from details: %#v", kept, details)
		}
	}
	if !strings.Contains(out, "10.88.112.204") || !strings.Contains(out, "clickhouse-eu-1.internal") {
		t.Errorf("output does not name the old and new host:\n%s", out)
	}

	// A converged database is left alone.
	fake.dbPuts = nil
	out, err = runClusterMetabaseSync(t, "--manifest", manifestPath, "--age-key", ageKey, "--url", srv.URL)
	if err != nil {
		t.Fatalf("second sync: %v\n%s", err, out)
	}
	if len(fake.dbPuts) != 0 {
		t.Fatalf("converged database rewritten: %v", fake.dbPuts)
	}
}

func TestClusterMetabaseSyncDryRunReportsDatabaseDriftWithoutWriting(t *testing.T) {
	_, _, restore := withTempHomeAndCwd(t)
	defer restore()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	manifestPath, ageKey := writeMetabaseGitops(t, "CLICKHOUSE_ANALYTICS_PASSWORD=analytics-secret\n")
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	out, err := runClusterMetabaseSync(t, "--manifest", manifestPath, "--age-key", ageKey, "--url", srv.URL, "--dry-run")
	if err != nil {
		t.Fatalf("dry-run sync: %v\n%s", err, out)
	}
	if len(fake.writes) != 0 {
		t.Fatalf("dry run wrote to Metabase: %v", fake.writes)
	}
	if !strings.Contains(out, `host 10.88.112.204 -> clickhouse-eu-1.internal`) {
		t.Fatalf("dry run does not report the host drift:\n%s", out)
	}
}

func TestClusterMetabaseSyncRefusesDatabaseConvergenceWithoutAnalyticsPassword(t *testing.T) {
	_, _, restore := withTempHomeAndCwd(t)
	defer restore()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	manifestPath, ageKey := writeMetabaseGitops(t, "")
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	out, err := runClusterMetabaseSync(t, "--manifest", manifestPath, "--age-key", ageKey, "--url", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "CLICKHOUSE_ANALYTICS_PASSWORD") {
		t.Fatalf("want an error naming CLICKHOUSE_ANALYTICS_PASSWORD, got %v\n%s", err, out)
	}
	if len(fake.writes) != 0 {
		t.Fatalf("sync wrote without a password to converge with: %v", fake.writes)
	}
}

// metabaseProvisionManifest is production's Metabase placement with ClickHouse
// moved to clickhouse-eu-1.
func metabaseProvisionManifest() *inventory.Manifest {
	return &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"central-eu-1":    {ExternalIP: "10.0.0.10", WireguardIP: "10.88.156.88"},
			"yuga-eu-1":       {ExternalIP: "10.0.0.11", WireguardIP: "10.88.112.204"},
			"clickhouse-eu-1": {ExternalIP: "10.0.0.12", WireguardIP: "10.88.111.139"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Instances: []inventory.PostgresInstance{{
					Name: "support", Host: "central-eu-1", Port: 5432,
					Databases: []inventory.DatabaseConfig{{Name: "metabase", Owner: "metabase"}},
				}},
			},
			ClickHouse: &inventory.ClickHouseConfig{
				Enabled:      true,
				Mode:         "native",
				Nodes:        []inventory.ClickHouseNode{{Host: "clickhouse-eu-1", ID: 1}},
				ReadEndpoint: "clickhouse-eu-1", WriteEndpoint: "clickhouse-eu-1",
				Port: 9000, Databases: []string{"periscope"},
			},
		},
		Observability: map[string]inventory.ServiceConfig{
			"metabase": {Enabled: true, Mode: "docker", Host: "central-eu-1"},
		},
	}
}

// routeDefaultTransportTo sends every request of a default http.Client to
// handler for the test's duration, so the Metabase URL the manifest derives is
// served by the fake.
func routeDefaultTransportTo(t *testing.T, handler http.Handler) *[]string {
	t.Helper()
	var hosts []string
	original := http.DefaultTransport
	http.DefaultTransport = metabaseRoundTrip(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	return &hosts
}

type metabaseRoundTrip func(*http.Request) (*http.Response, error)

func (f metabaseRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func runMetabaseProvisionTask(t *testing.T, sharedEnv map[string]string) (*fakeTaskProvisioner, error) {
	t.Helper()
	fake := &fakeTaskProvisioner{state: &detect.ServiceState{Exists: true, Running: true}}
	original := taskProvisioner
	taskProvisioner = func(string, *ssh.Pool) (provisioner.Provisioner, error) { return fake, nil }
	t.Cleanup(func() { taskProvisioner = original })
	task := &orchestrator.Task{Name: "metabase@central-eu-1", Type: "metabase", ServiceID: "metabase", Host: "central-eu-1", Phase: orchestrator.PhaseApplications}
	_, err := provisionTask(context.Background(), task, inventory.Host{Name: "central-eu-1"}, nil, metabaseProvisionManifest(), false, false, map[string]any{}, "", sharedEnv, nil, nil, nil)
	return fake, err
}

func metabaseProvisionEnv() map[string]string {
	return map[string]string{
		"POSTGRES_SUPPORT_PASSWORD":     "support-secret",
		"POSTGRES_METABASE_PASSWORD":    "metabase-secret",
		"METABASE_API_KEY":              "mb-api-key",
		"CLICKHOUSE_ANALYTICS_PASSWORD": "analytics-secret",
	}
}

func TestProvisionMetabaseConvergesClickHouseDatabaseToManifest(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	hosts := routeDefaultTransportTo(t, fake)

	if _, err := runMetabaseProvisionTask(t, metabaseProvisionEnv()); err != nil {
		t.Fatalf("provision metabase: %v", err)
	}
	if len(fake.dbPuts) != 1 {
		t.Fatalf("want one PUT /api/database/2 after Metabase is provisioned, got %d (writes %v)", len(fake.dbPuts), fake.writes)
	}
	details, _ := fake.dbPuts[0]["details"].(map[string]any)
	if details["host"] != "clickhouse-eu-1.internal" || details["password"] != "analytics-secret" {
		t.Fatalf("converged details = %#v", details)
	}
	for _, host := range *hosts {
		if host != "metabase.frameworks.network" {
			t.Fatalf("Metabase API reached at %q, want the manifest's metabase.frameworks.network", host)
		}
	}
	for _, key := range fake.apiKeys {
		if key != "mb-api-key" {
			t.Fatalf("Metabase API called with key %q", key)
		}
	}
}

func TestProvisionMetabaseWithoutAPIKeyLeavesDatabaseAlone(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	routeDefaultTransportTo(t, fake)
	env := metabaseProvisionEnv()
	delete(env, "METABASE_API_KEY")

	if _, err := runMetabaseProvisionTask(t, env); err != nil {
		t.Fatalf("provision metabase without an API key: %v", err)
	}
	if len(fake.apiKeys) != 0 {
		t.Fatalf("Metabase API called without an API key: %v", fake.writes)
	}
}

func runDoctorMetabaseDatabaseCheck(t *testing.T, env map[string]string) (doctorOutcome, bool) {
	t.Helper()
	rc := &resolvedCluster{ManifestPath: filepath.Join(t.TempDir(), "cluster.yaml"), Manifest: metabaseProvisionManifest()}
	for _, section := range doctorSections(rc, nil, env, "", "", doctorCrashWindow, true) {
		for _, check := range section.checks {
			if check.name == "Metabase ClickHouse database" {
				return check.run(context.Background()), true
			}
		}
	}
	return doctorOutcome{}, false
}

func TestDoctorReportsMetabaseDatabaseOffTheManifestClickHouseHost(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	routeDefaultTransportTo(t, fake)

	outcome, found := runDoctorMetabaseDatabaseCheck(t, metabaseProvisionEnv())
	if !found {
		t.Fatal("cluster doctor --deep does not check where the Metabase ClickHouse database connects")
	}
	if outcome.passed() || outcome.result == nil || !strings.Contains(outcome.result.Error, "host 10.88.112.204 -> clickhouse-eu-1.internal") {
		t.Fatalf("drifted database not reported: %+v", outcome.result)
	}
	if len(outcome.steps) == 0 || !strings.Contains(outcome.steps[0].Cmd, "cluster metabase sync") {
		t.Fatalf("drift remediation = %+v, want cluster metabase sync", outcome.steps)
	}
	if len(fake.writes) != 0 {
		t.Fatalf("doctor wrote to Metabase: %v", fake.writes)
	}

	fake.details["host"] = "clickhouse-eu-1.internal"
	outcome, _ = runDoctorMetabaseDatabaseCheck(t, metabaseProvisionEnv())
	if !outcome.passed() {
		t.Fatalf("converged database failed the check: %+v", outcome.result)
	}
}

func TestDoctorNotesUncheckedMetabaseDatabaseWithoutAPIKey(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{details: productionDriftedMetabaseDetails()}
	routeDefaultTransportTo(t, fake)
	env := metabaseProvisionEnv()
	delete(env, "METABASE_API_KEY")

	outcome, found := runDoctorMetabaseDatabaseCheck(t, env)
	if !found {
		t.Fatal("cluster doctor --deep does not check where the Metabase ClickHouse database connects")
	}
	if outcome.counted() || !strings.Contains(outcome.note, "METABASE_API_KEY") || len(fake.apiKeys) != 0 {
		t.Fatalf("missing API key outcome = %+v (calls %d), want an uncounted note", outcome, len(fake.apiKeys))
	}
}

// A Metabase API key outside the Administrators group reads databases
// without their connection details, as production's hand-made key does.
func TestProvisionMetabaseWithNonAdminAPIKeyWarnsAndSucceeds(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{}
	routeDefaultTransportTo(t, fake)

	var out bytes.Buffer
	err := convergeProvisionedMetabaseDatabase(context.Background(), &out, metabaseProvisionManifest(), metabaseProvisionEnv())
	if err != nil {
		t.Fatalf("a non-admin Metabase API key failed provisioning: %v", err)
	}
	if !strings.Contains(out.String(), "Administrators") || !strings.Contains(out.String(), "frameworks cluster metabase sync") {
		t.Fatalf("warning does not say what to do:\n%s", out.String())
	}
	if len(fake.writes) != 0 {
		t.Fatalf("wrote to Metabase without reading the stored connection: %v", fake.writes)
	}
	if _, err := runMetabaseProvisionTask(t, metabaseProvisionEnv()); err != nil {
		t.Fatalf("provision metabase with a non-admin API key: %v", err)
	}
}

func TestDoctorWarnsWhenMetabaseAPIKeyCannotReadConnection(t *testing.T) {
	fake := &fakeMetabaseWithDatabase{}
	routeDefaultTransportTo(t, fake)

	outcome, found := runDoctorMetabaseDatabaseCheck(t, metabaseProvisionEnv())
	if !found {
		t.Fatal("cluster doctor --deep does not check where the Metabase ClickHouse database connects")
	}
	if outcome.counted() || outcome.passed() || !strings.Contains(outcome.note, "Administrators") {
		t.Fatalf("hidden details outcome = %+v, want an uncounted warning naming the Administrators group", outcome)
	}
}

func TestClusterMetabaseSyncFailsWhenAPIKeyCannotReadConnection(t *testing.T) {
	_, _, restore := withTempHomeAndCwd(t)
	defer restore()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	manifestPath, ageKey := writeMetabaseGitops(t, "CLICKHOUSE_ANALYTICS_PASSWORD=analytics-secret\n")
	fake := &fakeMetabaseWithDatabase{}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	out, err := runClusterMetabaseSync(t, "--manifest", manifestPath, "--age-key", ageKey, "--url", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "Administrators") {
		t.Fatalf("want an error naming the Administrators group, got %v\n%s", err, out)
	}
}
