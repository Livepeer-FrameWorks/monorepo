package dashcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"frameworks/cli/pkg/metabase"

	gfdash "github.com/Livepeer-FrameWorks/monorepo/pkg/grafana"
	mbspecs "github.com/Livepeer-FrameWorks/monorepo/pkg/metabase"
	"gopkg.in/yaml.v3"
)

// TestAlertRulesReferenceKnownMetricsAndCarrySeverity holds the vmalert rules
// to the dashboard contract: every expression references a metric the
// platform exports, and every rule carries a severity Alertmanager routes on.
func TestAlertRulesReferenceKnownMetricsAndCarrySeverity(t *testing.T) {
	repoRoot := findRepoRoot(t)
	knownMetrics := loadDeclaredMetrics(t, repoRoot)

	entries, err := gfdash.Rules.ReadDir("rules")
	if err != nil {
		t.Fatal(err)
	}
	var failures []string
	ruleCount := 0
	for _, entry := range entries {
		content, err := gfdash.Rules.ReadFile("rules/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Groups []struct {
				Name  string `yaml:"name"`
				Rules []struct {
					Alert  string            `yaml:"alert"`
					Expr   string            `yaml:"expr"`
					Labels map[string]string `yaml:"labels"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		if err := yaml.Unmarshal(content, &doc); err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, group := range doc.Groups {
			for _, rule := range group.Rules {
				ruleCount++
				for _, unknown := range unknownPromMetrics(rule.Expr, knownMetrics) {
					failures = append(failures, fmt.Sprintf("%s/%s: %s\n  %s", entry.Name(), rule.Alert, unknown, rule.Expr))
				}
				if severity := rule.Labels["severity"]; severity != "critical" && severity != "warning" {
					failures = append(failures, fmt.Sprintf("%s/%s: severity %q, want critical or warning", entry.Name(), rule.Alert, severity))
				}
			}
		}
	}
	if ruleCount == 0 {
		t.Fatal("no embedded alert rules")
	}
	if len(failures) > 0 {
		t.Fatalf("alert rules reference unknown metrics or lack severity:\n%s", strings.Join(failures, "\n\n"))
	}
}

// jmxExporterMetrics derives the metric names the MirrorMaker2 JMX exporter
// config emits: each rule's name prefix joined with its attribute alternatives
// in snake_case, plus _total for COUNTER rules.
func jmxExporterMetrics(t *testing.T, repoRoot string) []string {
	t.Helper()
	path := filepath.Join(repoRoot, "ansible/collections/ansible_collections/frameworks/infra/roles/kafka_mirrormaker/templates/jmx-exporter.yml.j2")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	ruleRe := regexp.MustCompile(`(?m)^\s+- pattern: '.*<>\(([^)]+)\):'\n\s+name: (\S+)\$\d+\n\s+type: (\w+)`)
	matches := ruleRe.FindAllStringSubmatch(string(content), -1)
	if len(matches) == 0 {
		t.Fatalf("no JMX exporter rules parsed from %s", path)
	}
	var names []string
	for _, match := range matches {
		for _, attribute := range strings.Split(match[1], "|") {
			name := match[2] + strings.ReplaceAll(attribute, "-", "_")
			if match[3] == "COUNTER" {
				name += "_total"
			}
			names = append(names, name)
		}
	}
	return names
}

// kafkaServerJMXExporterMetrics derives the metric names the broker and
// controller JMX exporter config emits: each rule's first group lists the
// exported names and its name template ends in (or contains) $1. The exporter
// lowercases output names and turns hyphens into underscores.
func kafkaServerJMXExporterMetrics(t *testing.T, repoRoot string) []string {
	t.Helper()
	path := filepath.Join(repoRoot, "ansible/collections/ansible_collections/frameworks/infra/roles/kafka/templates/jmx-exporter.yml.j2")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	ruleRe := regexp.MustCompile(`(?m)^\s+- pattern: '[^(']*\(([A-Za-z0-9|-]+)\)[^']*'\n\s+name: (\S+)\n\s+type: GAUGE`)
	matches := ruleRe.FindAllStringSubmatch(string(content), -1)
	if len(matches) == 0 {
		t.Fatalf("no JMX exporter rules parsed from %s", path)
	}
	var names []string
	for _, match := range matches {
		for _, attribute := range strings.Split(match[1], "|") {
			name := strings.ReplaceAll(match[2], "$1", attribute)
			names = append(names, strings.ToLower(strings.ReplaceAll(name, "-", "_")))
		}
	}
	return names
}

// hostCrashScanMetrics reads the metric families the host crash scan writes
// for node_exporter's textfile collector from their "# TYPE" lines.
func hostCrashScanMetrics(t *testing.T, repoRoot string) []string {
	t.Helper()
	typeRe := regexp.MustCompile(`# TYPE (\S+) gauge`)
	var names []string
	for _, file := range []string{"host-crash-scan.awk", "host-crash-scan.sh"} {
		path := filepath.Join(repoRoot, "ansible/collections/ansible_collections/frameworks/infra/roles/prometheus_stack/files", file)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, match := range typeRe.FindAllStringSubmatch(string(content), -1) {
			names = append(names, match[1])
		}
	}
	if len(names) == 0 {
		t.Fatal("host crash scan declares no metric families")
	}
	return names
}

// infrastructureExporterMetrics are the third-party exporter series the
// infrastructure alert rules read: node_exporter (with the systemd collector's
// restart metrics), redis_exporter, postgres_exporter, YugabyteDB's
// /prometheus-metrics and ClickHouse's built-in Prometheus endpoint.
var infrastructureExporterMetrics = []string{
	"node_filesystem_avail_bytes",
	"node_filesystem_size_bytes",
	"node_filesystem_files_free",
	"node_filesystem_files",
	"node_filesystem_readonly",
	"node_disk_read_time_seconds_total",
	"node_disk_write_time_seconds_total",
	"node_disk_reads_completed_total",
	"node_disk_writes_completed_total",
	"node_disk_io_time_seconds_total",
	"node_cpu_seconds_total",
	"node_memory_MemAvailable_bytes",
	"node_memory_MemTotal_bytes",
	"node_pressure_memory_stalled_seconds_total",
	"node_vmstat_oom_kill",
	"node_load15",
	"node_timex_sync_status",
	"node_timex_offset_seconds",
	"node_timex_maxerror_seconds",
	"node_systemd_service_restart_total",
	"node_systemd_unit_state",
	"redis_up",
	"redis_master_link_up",
	"redis_instance_info",
	"redis_rdb_last_bgsave_status",
	"pg_up",
	"pg_replication_lag_seconds",
	"pg_replication_is_replica",
	"is_raft_leader",
	"follower_lag_ms",
	"hybrid_clock_skew",
	"ClickHouseMetrics_ReadonlyReplica",
	"ClickHouseMetrics_ZooKeeperSession",
	"ClickHouseMetrics_BrokenDistributedFilesToInsert",
	"ClickHouseAsyncMetrics_ReplicasMaxAbsoluteDelay",
	"ClickHouseAsyncMetrics_MaxPartCountForPartition",
}

// TestInfrastructureAlertRulesCoverEveryTier holds the infrastructure rule set
// to the tiers a staging incident went unalerted on: host disk/filesystem/
// memory/load, systemd restarts and process crashes, the Kafka KRaft quorum
// and replication, YugabyteDB leadership, Redis, PostgreSQL and ClickHouse.
func TestInfrastructureAlertRulesCoverEveryTier(t *testing.T) {
	content, err := gfdash.Rules.ReadFile("rules/infrastructure.yml")
	if err != nil {
		t.Fatalf("infrastructure alert rules are not embedded: %v", err)
	}
	var doc struct {
		Groups []struct {
			Rules []struct {
				Alert string `yaml:"alert"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		t.Fatalf("parse infrastructure.yml: %v", err)
	}
	present := map[string]bool{}
	for _, group := range doc.Groups {
		for _, rule := range group.Rules {
			present[rule.Alert] = true
		}
	}
	for _, want := range []string{
		"HostFilesystemSpaceLow", "HostFilesystemFillingUp", "HostDiskIOLatencyHigh", "HostMemoryLow",
		"HostMemoryPressure", "HostOOMKill", "HostLoadHigh", "HostClockNotSynchronised", "HostClockErrorHigh", "HostExporterDown",
		"SystemdServiceRestarting", "SystemdServiceRestartLoop", "SystemdUnitFailed", "HostProcessCrashed", "HostCrashScanStale",
		"KafkaQuorumNoLeader", "KafkaQuorumElectionChurn", "KafkaNoActiveController", "KafkaOfflinePartitions",
		"KafkaUnderMinISRPartitions", "KafkaUnderReplicatedPartitions", "KafkaControllerEventQueueSlow",
		"YugabyteTableLeaderless", "YugabyteTabletLeaderless", "YugabyteFollowerLagHigh", "YugabyteClockSkewHigh", "YugabyteDiskSpaceLow",
		"RedisDown", "RedisReplicaMasterLinkDown", "RedisPrimaryCountWrong",
		"PostgresDown", "PostgresReplicationLagHigh",
		"ClickHouseReadonlyReplica", "ClickHouseKeeperSessionLost", "ClickHouseReplicationDelay",
	} {
		if !present[want] {
			t.Errorf("infrastructure alert rules lack %s", want)
		}
	}
}

func TestGrafanaDashboardQueriesReferenceKnownMetrics(t *testing.T) {
	repoRoot := findRepoRoot(t)
	knownMetrics := loadDeclaredMetrics(t, repoRoot)

	// Every CLI-embedded dashboard: all PromQL must reference metrics that
	// the Go code actually declares.
	dashboards := embeddedGrafanaDashboards(t)

	var failures []string
	for name, content := range dashboards {
		for _, expr := range grafanaExpressions(t, name, content) {
			for _, unknown := range unknownPromMetrics(expr, knownMetrics) {
				failures = append(failures, fmt.Sprintf("%s: %s\n  %s", name, unknown, expr))
			}
		}
	}
	if len(failures) > 0 {
		t.Fatalf("Grafana dashboards reference metrics that are not declared or allowlisted:\n%s", strings.Join(failures, "\n\n"))
	}
}

// Embedded dashboards must be classic-schema (the sync pushes via
// /api/dashboards/db, which V2 exports cannot use) with stable uids (the
// sync's idempotence keys on them).
func TestEmbeddedGrafanaDashboardsAreClassicWithUIDs(t *testing.T) {
	for name, content := range embeddedGrafanaDashboards(t) {
		var dash map[string]any
		if err := json.Unmarshal(content, &dash); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := dash["panels"]; !ok {
			t.Errorf("%s is not a classic-schema dashboard (no panels)", name)
		}
		if uid, _ := dash["uid"].(string); uid == "" {
			t.Errorf("%s has no uid", name)
		}
	}
}

// ClickHouse-backed Grafana panels (rawSql) are validated against the
// Periscope schema the same way the Metabase cards are.
func TestGrafanaClickHouseQueriesMatchPeriscopeSchema(t *testing.T) {
	repoRoot := findRepoRoot(t)
	schema := loadClickHouseSchema(t, repoRoot)

	var failures []string
	for name, content := range embeddedGrafanaDashboards(t) {
		var doc any
		if err := json.Unmarshal(content, &doc); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var queries []string
		walkJSON(doc, func(obj map[string]any) {
			if raw, ok := obj["rawSql"].(string); ok && strings.TrimSpace(raw) != "" {
				queries = append(queries, raw)
			}
		})
		for _, query := range queries {
			for _, err := range validateClickHouseQuery(stripGrafanaMacros(query), schema) {
				failures = append(failures, fmt.Sprintf("%s: %s\n  %s", name, err, query))
			}
		}
	}
	if len(failures) > 0 {
		t.Fatalf("Grafana ClickHouse panels diverge from the Periscope schema:\n%s", strings.Join(failures, "\n"))
	}
}

// stripGrafanaMacros removes $__timeFilter(col) / $__timeInterval(col) style
// macros, keeping the column argument so it still gets validated.
func stripGrafanaMacros(query string) string {
	return grafanaMacroRe.ReplaceAllString(query, "$1")
}

var grafanaMacroRe = regexp.MustCompile(`\$__[A-Za-z]+\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`)

func embeddedGrafanaDashboards(t *testing.T) map[string][]byte {
	t.Helper()

	entries, err := gfdash.Content.ReadDir("dashboards")
	if err != nil {
		t.Fatal(err)
	}
	dashboards := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		content, err := gfdash.Content.ReadFile("dashboards/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		dashboards[entry.Name()] = content
	}
	if len(dashboards) == 0 {
		t.Fatal("no embedded grafana dashboards")
	}
	return dashboards
}

func TestMetabaseCardQueriesMatchPeriscopeSchema(t *testing.T) {
	repoRoot := findRepoRoot(t)
	schema := loadClickHouseSchema(t, repoRoot)

	spec := loadEmbeddedMetabaseSpec(t, "periscope_cards.yaml")
	var failures []string
	for _, card := range spec.Cards {
		if strings.TrimSpace(card.Query) == "" {
			failures = append(failures, fmt.Sprintf("%s has an empty query", card.Slug))
			continue
		}
		for _, err := range validateClickHouseQuery(card.Query, schema) {
			failures = append(failures, fmt.Sprintf("%s: %s", card.Slug, err))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("Metabase card SQL diverges from the Periscope ClickHouse schema:\n%s", strings.Join(failures, "\n"))
	}
}

// The activity cards reach Postgres through ClickHouse's postgresql() table
// function (named collections quartermaster_pg / commodore_pg / purser_pg),
// so their identifiers are validated against the Postgres schema files in
// addition to the Periscope ClickHouse schema.
func TestMetabaseActivityCardQueriesMatchSchema(t *testing.T) {
	repoRoot := findRepoRoot(t)
	schema := loadClickHouseSchema(t, repoRoot)
	loadPostgresSchema(t, repoRoot, schema)

	spec := loadEmbeddedMetabaseSpec(t, "activity_cards.yaml")
	var failures []string
	for _, card := range spec.Cards {
		if strings.TrimSpace(card.Query) == "" {
			failures = append(failures, fmt.Sprintf("%s has an empty query", card.Slug))
			continue
		}
		for _, err := range validateClickHouseQuery(card.Query, schema) {
			failures = append(failures, fmt.Sprintf("%s: %s", card.Slug, err))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("Metabase activity card SQL diverges from the ClickHouse/Postgres schemas:\n%s", strings.Join(failures, "\n"))
	}
}

type tableSchema map[string]map[string]bool

func findRepoRoot(t *testing.T) string {
	t.Helper()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for dir := wd; ; dir = filepath.Dir(dir) {
		if fileExists(filepath.Join(dir, "pkg/grafana/dashboards/frameworks-ops.json")) &&
			fileExists(filepath.Join(dir, "pkg/database/sql/clickhouse/periscope.sql")) {
			return dir
		}
		if dir == filepath.Dir(dir) {
			t.Fatal("could not find repo root")
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func grafanaExpressions(t *testing.T, name string, content []byte) []string {
	t.Helper()

	var doc any
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}

	var expressions []string
	walkJSON(doc, func(obj map[string]any) {
		if expr, ok := obj["expr"].(string); ok && strings.TrimSpace(expr) != "" {
			expressions = append(expressions, expr)
		}
	})
	sort.Strings(expressions)
	return expressions
}

func walkJSON(v any, visit func(map[string]any)) {
	switch typed := v.(type) {
	case map[string]any:
		visit(typed)
		for _, child := range typed {
			walkJSON(child, visit)
		}
	case []any:
		for _, child := range typed {
			walkJSON(child, visit)
		}
	}
}

func loadDeclaredMetrics(t *testing.T, repoRoot string) map[string]bool {
	t.Helper()

	metrics := map[string]bool{
		"up":                                     true,
		"vm_rows_inserted_total":                 true,
		"vmagent_remotewrite_pending_data_bytes": true,
		"vmagent_remotewrite_packets_dropped_total": true,
		"vm_promscrape_scrapes_failed_total":        true,
		"process_resident_memory_bytes":             true,
		"go_goroutines":                             true,
		"go_memstats_heap_alloc_bytes":              true,
		"go_threads":                                true,
		"circuit_breaker_state":                     true,
		"circuit_breaker_state_transitions_total":   true,
		// vmalert's own per-rule gauge, and the alert state series it writes
		// to VictoriaMetrics through -remoteWrite.url.
		"vmalert_alerts_firing": true,
		"ALERTS":                true,
	}
	for _, name := range jmxExporterMetrics(t, repoRoot) {
		metrics[name] = true
	}
	for _, name := range kafkaServerJMXExporterMetrics(t, repoRoot) {
		metrics[name] = true
	}
	for _, name := range hostCrashScanMetrics(t, repoRoot) {
		metrics[name] = true
	}
	for _, name := range infrastructureExporterMetrics {
		metrics[name] = true
	}

	err := walkRepoGoSources(repoRoot, func(path string) error {
		contentBytes, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		content := string(contentBytes)
		prefixes := collectorPrefixes(content)
		for _, prefix := range prefixes {
			addMetric(metrics, prefix+"_http_requests_total")
			addMetric(metrics, prefix+"_http_request_duration_seconds")
			addMetric(metrics, prefix+"_active_connections")
			addMetric(metrics, prefix+"_service_info")
		}
		for _, name := range metricCollectorNames(content) {
			for _, prefix := range prefixes {
				addMetric(metrics, prefix+"_"+name)
			}
		}
		if strings.Contains(content, ".CreateKafkaMetrics(") {
			for _, prefix := range prefixes {
				addMetric(metrics, prefix+"_kafka_messages_total")
				addMetric(metrics, prefix+"_kafka_operation_duration_seconds")
				addMetric(metrics, prefix+"_kafka_consumer_lag")
			}
		}
		if strings.Contains(content, ".RegisterDBStats(") {
			for _, prefix := range prefixes {
				addMetric(metrics, prefix+"_db_open_connections")
				addMetric(metrics, prefix+"_db_in_use_connections")
				addMetric(metrics, prefix+"_db_idle_connections")
				addMetric(metrics, prefix+"_db_wait_count_total")
				addMetric(metrics, prefix+"_db_wait_duration_seconds_total")
			}
		}
		for _, name := range prometheusOptionNames(content) {
			addMetric(metrics, name)
			for _, namespace := range prometheusNamespaces(content) {
				addMetric(metrics, namespace+"_"+name)
			}
		}
		// Custom collectors describe their series with prometheus.NewDesc; a
		// literal first argument is the full metric name.
		for _, match := range prometheusDescNameRe.FindAllStringSubmatch(content, -1) {
			addMetric(metrics, match[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return metrics
}

// walkRepoGoSources calls fn for every non-test Go file of the repository.
// It skips the process temp directory, which a checkout may contain when
// TMPDIR points inside it: other test packages create and remove files there
// concurrently, and none of them declare platform metrics.
func walkRepoGoSources(root string, fn func(path string) error) error {
	tempDir, _ := filepath.Abs(os.TempDir())
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "dist", "build", ".svelte-kit":
				return filepath.SkipDir
			}
			if abs, absErr := filepath.Abs(path); absErr == nil && abs == tempDir && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		return fn(path)
	})
}

var collectorPrefixRe = regexp.MustCompile(`NewMetricsCollector\(\s*"([^"]+)"`)
var metricCollectorNameRe = regexp.MustCompile(`(?s)\.New(?:Counter|Gauge|Histogram|Summary)\(\s*"([^"]+)"`)
var prometheusNameRe = regexp.MustCompile(`Name:\s*"([^"]+)"`)
var prometheusNamespaceRe = regexp.MustCompile(`Namespace:\s*"([^"]+)"`)
var prometheusDescNameRe = regexp.MustCompile(`prometheus\.NewDesc\(\s*"([^"]+)"\s*,`)

func collectorPrefixes(content string) []string {
	var prefixes []string
	for _, match := range collectorPrefixRe.FindAllStringSubmatch(content, -1) {
		prefixes = append(prefixes, sanitizeMetricPart(match[1]))
	}
	return dedupe(prefixes)
}

func metricCollectorNames(content string) []string {
	var names []string
	for _, match := range metricCollectorNameRe.FindAllStringSubmatch(content, -1) {
		names = append(names, match[1])
	}
	return dedupe(names)
}

func prometheusOptionNames(content string) []string {
	var names []string
	for _, match := range prometheusNameRe.FindAllStringSubmatch(content, -1) {
		if strings.HasPrefix(match[1], "test_") {
			continue
		}
		names = append(names, match[1])
	}
	return dedupe(names)
}

func prometheusNamespaces(content string) []string {
	var namespaces []string
	for _, match := range prometheusNamespaceRe.FindAllStringSubmatch(content, -1) {
		namespaces = append(namespaces, sanitizeMetricPart(match[1]))
	}
	return dedupe(namespaces)
}

func sanitizeMetricPart(value string) string {
	return strings.ReplaceAll(value, "-", "_")
}

func addMetric(metrics map[string]bool, name string) {
	metrics[name] = true
}

func unknownPromMetrics(expr string, known map[string]bool) []string {
	var unknown []string
	for _, pattern := range promNameMatcherRe.FindAllStringSubmatch(expr, -1) {
		if !matchesKnownMetric(pattern[1], known) {
			unknown = append(unknown, "__name__=~"+pattern[1])
		}
	}

	expr = stripQuotedStrings(expr)
	seen := map[string]bool{}
	for _, token := range promTokenRe.FindAllString(expr, -1) {
		if seen[token] || !looksLikeMetric(token) || promIgnoreToken(token) {
			continue
		}
		seen[token] = true
		if !knownMetric(token, known) {
			unknown = append(unknown, token)
		}
	}
	sort.Strings(unknown)
	return unknown
}

var promNameMatcherRe = regexp.MustCompile(`__name__\s*=~\s*"([^"]+)"`)
var promTokenRe = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)

func matchesKnownMetric(pattern string, known map[string]bool) bool {
	re, err := regexp.Compile("^" + pattern + "$")
	if err != nil {
		return false
	}
	for metric := range known {
		if re.MatchString(metric) || re.MatchString(metric+"_bucket") || re.MatchString(metric+"_sum") || re.MatchString(metric+"_count") {
			return true
		}
	}
	return false
}

func looksLikeMetric(token string) bool {
	if token == "up" || token == "ALERTS" {
		return true
	}
	prefixes := []string{
		"bridge_", "commodore_", "deckhand_", "decklog_", "foghorn_",
		"helmsman_", "navigator_", "periscope_", "privateer_", "purser_",
		"quartermaster_", "signalman_", "skipper_", "steward_", "stream_",
		"victoriametrics_", "vm_", "vmagent_", "vm_promscrape_", "vmalert_",
		"kafka_connect_mirror_", "kafka_server_", "kafka_controller_", "kafka_raft_",
		"kafka_broker_", "node_", "redis_", "pg_", "frameworks_host_", "ClickHouse",
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	return strings.HasSuffix(token, "_total") ||
		strings.HasSuffix(token, "_seconds") ||
		strings.HasSuffix(token, "_bucket") ||
		strings.HasSuffix(token, "_bytes") ||
		strings.HasSuffix(token, "_connections")
}

func promIgnoreToken(token string) bool {
	if strings.HasPrefix(token, "__") {
		return true
	}
	_, ok := promIgnoredTokens[token]
	return ok
}

var promIgnoredTokens = set(
	"absent", "avg", "bottomk", "bool", "by", "clamp_min", "count", "count_values",
	"group_left", "group_right", "histogram_quantile", "ignoring", "increase", "irate",
	"label_values", "max", "min", "on", "quantile", "rate", "scalar", "sort_desc", "sum",
	"vector", "without",
	"algorithm", "blocking", "channel", "class", "client", "direction", "endpoint",
	"error_type", "event_type", "frameworks_service", "host", "instance", "job", "layer",
	"le", "method", "node_id", "operation", "partition", "port", "provider", "query",
	"query_type", "reason", "result", "selected_node", "service", "status", "stream",
	"table", "tenant_id", "topic", "trigger_type", "type", "url",
	"node", "service", "rate_interval",
	"kafka_region", "redis_cluster", "node_id", "changes", "delta", "predict_linear", "time",
	"abs", "unless", "and", "or", "max_over_time",
)

func knownMetric(metric string, known map[string]bool) bool {
	if known[metric] {
		return true
	}
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if strings.HasSuffix(metric, suffix) && known[strings.TrimSuffix(metric, suffix)] {
			return true
		}
	}
	return false
}

// loadEmbeddedMetabaseSpec reads a spec from the CLI-embedded set, so this
// test also guards the embed: a spec on disk but missing from (or broken in)
// the binary fails here instead of at `cluster metabase sync` time.
func loadEmbeddedMetabaseSpec(t *testing.T, name string) metabase.Spec {
	t.Helper()

	content, err := mbspecs.Content.ReadFile("specs/" + name)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := metabase.ParseSpec(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Cards) == 0 {
		t.Fatalf("%s has no cards", name)
	}
	if spec.Dashboard == "" {
		t.Fatalf("%s does not declare a dashboard", name)
	}
	return spec
}

// loadPostgresSchema merges the analytics-reachable Postgres service schemas
// into the table map. The DDL parser is loose (constraint lines may add bogus
// "columns"), which only widens the allowlist — fine for drift detection.
func loadPostgresSchema(t *testing.T, repoRoot string, schema tableSchema) {
	t.Helper()

	for _, name := range []string{"quartermaster", "commodore", "purser"} {
		path := filepath.Join(repoRoot, "pkg/database/sql/schema", name+".sql")
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		parseClickHouseDDL(string(content), schema)
	}
}

func loadClickHouseSchema(t *testing.T, repoRoot string) tableSchema {
	t.Helper()

	schema := tableSchema{}
	paths := []string{filepath.Join(repoRoot, "pkg/database/sql/clickhouse/periscope.sql")}
	migrationRoot := filepath.Join(repoRoot, "pkg/database/sql/clickhouse/migrations/periscope")
	err := filepath.WalkDir(migrationRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".sql") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)

	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		parseClickHouseDDL(string(content), schema)
	}
	return schema
}

func parseClickHouseDDL(content string, schema tableSchema) {
	content = stripSQLComments(content)
	for _, match := range createTableRe.FindAllStringSubmatchIndex(content, -1) {
		tableName := normalizeTableName(content[match[2]:match[3]])
		openParen := match[1] - 1
		closeParen := findMatchingParen(content, openParen)
		if closeParen == -1 {
			continue
		}
		ensureTable(schema, tableName)
		for _, column := range parseColumns(content[openParen+1 : closeParen]) {
			schema[tableName][column] = true
		}
	}
	for _, stmt := range splitSQLStatements(content) {
		match := alterTableRe.FindStringSubmatch(stmt)
		if match == nil {
			continue
		}
		tableName := normalizeTableName(match[1])
		ensureTable(schema, tableName)
		for _, add := range addColumnRe.FindAllStringSubmatch(stmt, -1) {
			schema[tableName][add[1]] = true
		}
	}
	for _, stmt := range splitSQLStatements(content) {
		match := createViewRe.FindStringSubmatch(stmt)
		if match == nil {
			continue
		}
		tableName := normalizeTableName(match[1])
		ensureTable(schema, tableName)
		// A `SELECT *` view exposes exactly its base table's columns, which the
		// explicit column parse cannot see; inherit them so readers of the view
		// validate against the real column set.
		if selectIsStar(stmt) {
			for _, base := range queryTables(stmt) {
				for column := range schema[base] {
					schema[tableName][column] = true
				}
			}
		}
		for _, column := range parseSelectColumns(stmt) {
			schema[tableName][column] = true
		}
	}
}

func selectIsStar(stmt string) bool {
	selectIdx := indexSQLKeyword(stmt, "select")
	fromIdx := indexSQLKeyword(stmt, "from")
	if selectIdx < 0 || fromIdx <= selectIdx {
		return false
	}
	return strings.TrimSpace(stmt[selectIdx+len("select"):fromIdx]) == "*"
}

var createTableRe = regexp.MustCompile(`(?i)CREATE\s+(?:TABLE|DICTIONARY)\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_.]*)\s*\(`)
var createViewRe = regexp.MustCompile(`(?i)\bCREATE\s+(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_.]*)\s+`)
var alterTableRe = regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_.]*)\b`)
var addColumnRe = regexp.MustCompile(`(?i)ADD\s+COLUMN\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*)\b`)

func ensureTable(schema tableSchema, table string) {
	if schema[table] == nil {
		schema[table] = map[string]bool{}
	}
}

func parseColumns(body string) []string {
	var columns []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, ","))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		column := strings.Trim(fields[0], "`")
		if ddlNonColumnToken(column) {
			continue
		}
		columns = append(columns, column)
	}
	return columns
}

func parseSelectColumns(stmt string) []string {
	selectIdx := indexSQLKeyword(stmt, "select")
	fromIdx := indexSQLKeyword(stmt, "from")
	if selectIdx < 0 || fromIdx <= selectIdx {
		return nil
	}
	var columns []string
	for _, expr := range splitTopLevelComma(stmt[selectIdx+len("select") : fromIdx]) {
		expr = strings.TrimSpace(expr)
		if expr == "" {
			continue
		}
		if match := sqlAliasRe.FindStringSubmatch(expr); match != nil {
			columns = append(columns, match[1])
			continue
		}
		if column := trailingIdentifier(expr); column != "" && !sqlKeywordOrFunction(column) {
			columns = append(columns, column)
		}
	}
	return dedupe(columns)
}

func indexSQLKeyword(stmt, keyword string) int {
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(keyword) + `\b`)
	loc := re.FindStringIndex(stmt)
	if loc == nil {
		return -1
	}
	return loc[0]
}

func splitTopLevelComma(input string) []string {
	var parts []string
	start := 0
	depth := 0
	for i, r := range input {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, input[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, input[start:])
	return parts
}

func trailingIdentifier(expr string) string {
	matches := sqlTokenRe.FindAllString(expr, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func ddlNonColumnToken(token string) bool {
	switch strings.ToUpper(token) {
	case "INDEX", "PROJECTION", "CONSTRAINT", "PRIMARY", "ORDER", "PARTITION", "TTL", "SETTINGS", "ENGINE":
		return true
	default:
		return false
	}
}

func validateClickHouseQuery(query string, schema tableSchema) []string {
	var failures []string
	tables := queryTables(query)
	if len(tables) == 0 {
		return []string{"query does not reference a table"}
	}
	for _, table := range tables {
		if schema[table] == nil {
			failures = append(failures, fmt.Sprintf("unknown table %q", table))
		}
	}
	if len(failures) > 0 {
		return failures
	}

	allowed := set("periscope")
	for _, table := range tables {
		allowed[table] = true
		for column := range schema[table] {
			allowed[column] = true
		}
	}
	for _, alias := range sqlAliases(query) {
		allowed[alias] = true
	}

	scrubbed := stripQuotedStrings(stripSQLComments(query))
	for _, token := range sqlTokenRe.FindAllString(scrubbed, -1) {
		if sqlKeywordOrFunction(token) || allowed[token] {
			continue
		}
		failures = append(failures, fmt.Sprintf("unknown identifier %q", token))
	}
	return dedupe(failures)
}

func queryTables(query string) []string {
	var tables []string
	for _, match := range sqlTableRefRe.FindAllStringSubmatch(query, -1) {
		name := normalizeTableName(match[1])
		// postgresql(...) is a table function, not a table; the referenced
		// Postgres table is extracted below.
		if strings.EqualFold(name, "postgresql") {
			continue
		}
		tables = append(tables, name)
	}
	for _, match := range pgTableFnRe.FindAllStringSubmatch(query, -1) {
		tables = append(tables, normalizeTableName(match[1]))
	}
	return dedupe(tables)
}

func sqlAliases(query string) []string {
	var aliases []string
	for _, match := range sqlAliasRe.FindAllStringSubmatch(query, -1) {
		aliases = append(aliases, match[1])
	}
	return dedupe(aliases)
}

var sqlTableRefRe = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+([A-Za-z_][A-Za-z0-9_.]*)`)
var pgTableFnRe = regexp.MustCompile(`(?i)\bpostgresql\(\s*[A-Za-z_][A-Za-z0-9_]*\s*,\s*table\s*=\s*'([^']+)'\s*\)`)
var sqlAliasRe = regexp.MustCompile(`(?i)\bAS\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
var sqlTokenRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

func normalizeTableName(value string) string {
	value = strings.Trim(value, "`")
	if dot := strings.LastIndex(value, "."); dot >= 0 {
		value = value[dot+1:]
	}
	return value
}

func sqlKeywordOrFunction(token string) bool {
	_, ok := sqlIgnoredTokens[strings.ToLower(token)]
	return ok
}

var sqlIgnoredTokens = lowerSet(
	"select", "from", "where", "group", "by", "order", "limit", "as", "and", "or",
	"is", "not", "null", "interval", "hour", "day", "final", "distinct", "desc", "asc",
	"count", "countif", "round", "avgif", "quantileif", "nullif", "coalesce",
	"max", "min", "sum", "ifnull", "pow", "argmax", "tostartofhour", "now",
	"today", "todate", "todatetime", "uniqexact", "quantile",
	"left", "join", "on", "having", "if", "empty", "tuple", "tostring",
	"touint64", "dictgetordefault", "uniqcombinedmerge", "tostartofweek",
	"positioncaseinsensitive",
	// postgresql(<collection>, table='...') table-function plumbing; the
	// collection names are defined in config.d/named-collections.xml.
	"postgresql", "table", "quartermaster_pg", "commodore_pg", "purser_pg",
)

func stripSQLComments(content string) string {
	content = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(content, " ")
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, "--"); idx >= 0 {
			lines[i] = line[:idx]
		}
	}
	return strings.Join(lines, "\n")
}

func stripQuotedStrings(content string) string {
	content = regexp.MustCompile(`'([^']|'')*'`).ReplaceAllString(content, " ")
	content = regexp.MustCompile(`"([^"\\]|\\.)*"`).ReplaceAllString(content, " ")
	return content
}

func splitSQLStatements(content string) []string {
	var statements []string
	for _, stmt := range strings.Split(content, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt != "" {
			statements = append(statements, stmt)
		}
	}
	return statements
}

func findMatchingParen(content string, open int) int {
	depth := 0
	for i := open; i < len(content); i++ {
		switch content[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func set(values ...string) map[string]bool {
	result := make(map[string]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}

func lowerSet(values ...string) map[string]bool {
	result := make(map[string]bool, len(values))
	for _, value := range values {
		result[strings.ToLower(value)] = true
	}
	return result
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	var result []string
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
