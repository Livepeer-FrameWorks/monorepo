//go:build yugabyte_role_engine

package provisioner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/internal/releases"

	"gopkg.in/yaml.v3"
)

// TestYugabyteRoleAppliesEveryServiceBaseline runs the yugabyte role's init and schema task files through
// ansible-playbook, with the collections the CLI pins, against the pinned contract engine running the production
// Read Committed flag. Every platform database is created in its declared layout and receives the baseline the CLI
// renders for it, as `cluster provision` and a release that adds a database do. The engine container is laid out as
// a role-managed host: the selected release is reachable through /opt/yugabyte/current.
//
// Needs Docker, ansible-playbook, and the pinned collections (make ansible-galaxy-install). The engine containers run
// without a network; only building the engine image, once per host, fetches the role's psycopg2 prerequisite.
func TestYugabyteRoleAppliesEveryServiceBaseline(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-schema-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	services := ybRoleServices(t)
	items, cleanup, err := BuildSchemaItemsForEngine(services.schemaDatabases, SQLEngineYugabyte)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != len(services.names) {
		t.Fatalf("rendered %d baselines for %d service databases", len(items), len(services.names))
	}
	ybRoleProvision(t, repo, container, services, items)

	floor := releases.SchemaMigrationFloor()
	for _, name := range services.names {
		got := ybRoleQuery(t, container, name, "SELECT yb_is_database_colocated()::text || '|' || (SELECT floor FROM public._schema_baseline) || '|' || (SELECT count(*) FROM information_schema.tables WHERE table_schema = current_database() AND table_type = 'BASE TABLE')::text")
		parts := strings.Split(got, "|")
		if len(parts) != 3 {
			t.Fatalf("%s: unexpected probe output %q", name, got)
		}
		if want := fmt.Sprint(services.colocated[name]); parts[0] != want {
			t.Errorf("%s: colocated = %s, want %s", name, parts[0], want)
		}
		if parts[1] != floor {
			t.Errorf("%s: baseline marker = %q, want %q: the baseline did not run to its end", name, parts[1], floor)
		}
		if parts[2] == "0" {
			t.Errorf("%s: the service schema has no tables", name)
		}
	}
}

// TestYugabyteRoleBaselineApplyReplaysAfterARetryableFailure applies the commodore baseline through the role with
// a statement after its last one that fails with SQLSTATE 40001 on its first run, as a DDL statement that hits a read
// restart on pg_yb_catalog_version does: YSQL cannot retry it, so the role runs the whole file again, over the
// tables and non-concurrent indexes its first run left, and the database ends with the complete baseline.
func TestYugabyteRoleBaselineApplyReplaysAfterARetryableFailure(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-baseline-retry-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	services := ybRoleServices(t, "commodore")
	items, cleanup, err := BuildSchemaItemsForEngine(services.schemaDatabases, SQLEngineYugabyte)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatal(err)
	}
	src, _ := items[0]["src"].(string)
	baseline, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	const readRestartOnFirstRun = `
CREATE TABLE IF NOT EXISTS public.baseline_apply_runs (run_at TIMESTAMPTZ NOT NULL DEFAULT now());
INSERT INTO public.baseline_apply_runs DEFAULT VALUES;
DO $$
BEGIN
  IF (SELECT count(*) FROM public.baseline_apply_runs) = 1 THEN
    RAISE EXCEPTION 'Restart read required' USING ERRCODE = '40001';
  END IF;
END $$;
`
	if err = os.WriteFile(src, append(baseline, readRestartOnFirstRun...), 0o600); err != nil {
		t.Fatal(err)
	}

	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{
		"yugabyte_databases":           services.databases,
		"yugabyte_database_placements": services.placements,
		"yugabyte_schema_items":        items,
	}, `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: init.yml
    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: schema.yml
`)
	if err != nil {
		t.Fatalf("baseline apply failed although its only failure was retryable: %v\n%s", err, ybRoleTail(output, 20000))
	}
	// The table counts the runs: 2 is the failed run and the replay that completed the file.
	got := ybRoleQuery(t, container, "commodore", `SELECT (SELECT count(*) FROM public.baseline_apply_runs)::text || '|' ||
  (SELECT floor FROM public._schema_baseline) || '|' ||
  (SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'commodore' AND NOT (i.indisvalid AND i.indisready))::text`)
	if want := "2|" + releases.SchemaMigrationFloor() + "|0"; got != want {
		t.Fatalf("baseline runs|marker|invalid indexes = %s, want %s", got, want)
	}
}

// TestYugabyteRoleFreshInstallAppliesEveryMigration provisions every platform database in its declared layout from its
// current baseline through the role, then applies every embedded migration up to the pending release, one phase at a
// time through migrate.yml, as `cluster provision` and the releases that follow it do. A fresh database replays the
// post-floor migrations over a baseline that already holds their effect, including files that write rows and then
// alter a table of the same colocated database. Every item must apply and be recorded, and every index must be valid.
func TestYugabyteRoleFreshInstallAppliesEveryMigration(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-fresh-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	services := ybRoleServices(t)
	items, cleanup, err := BuildSchemaItemsForEngine(services.schemaDatabases, SQLEngineYugabyte)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatal(err)
	}
	ybRoleProvision(t, repo, container, services, items)

	target := ybRolePendingRelease(t)
	applied := map[string]int{}
	for _, phase := range []string{"expand", "postdeploy", "contract"} {
		phaseItems, buildErr := BuildMigrationItemsForEngine(services.schemaDatabases, phase, target, SQLEngineYugabyte)
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		ybRoleMigrate(t, repo, container, phase, phaseItems)
		for _, item := range phaseItems {
			applied[item["db"].(string)]++
		}
	}
	ybRoleRequireApplied(t, container, services.names, applied)
}

// TestYugabyteRoleUpgradeAppliesPendingMigrations builds every platform database in its declared layout from the
// baseline of the newest shipped tag older than the release of commodore's expand 006_media_authority_use.sql, as an
// existing cluster holds it, and upgrades it through the role with every migration newer than that tag, one phase at
// a time. That file inserts a row and then alters a table of the same colocated database, which a single-transaction
// apply loses to a 40001 abort. The starting tag follows the file's release, not the latest tag, so the file stays in
// the upgrade once its own release is tagged.
func TestYugabyteRoleUpgradeAppliesPendingMigrations(t *testing.T) {
	repo := ybRoleRepo(t)
	services := ybRoleServices(t)
	target := ybRolePendingRelease(t)
	phases := []string{"expand", "postdeploy", "contract"}
	itemsByPhase := map[string][]map[string]any{}
	for _, phase := range phases {
		phaseItems, buildErr := BuildMigrationItemsForEngine(services.schemaDatabases, phase, target, SQLEngineYugabyte)
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		itemsByPhase[phase] = phaseItems
	}
	var release string
	for _, item := range itemsByPhase["expand"] {
		if item["db"] == "commodore" && item["filename"] == "006_media_authority_use.sql" {
			release = item["version"].(string)
		}
	}
	if release == "" {
		t.Fatal("commodore expand 006_media_authority_use.sql is not offered; the upgrade proves nothing about colocated DML-then-DDL files")
	}
	fromTag := ybRoleShippedTagBefore(t, repo, release)

	container := fmt.Sprintf("fw-yb-role-upgrade-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)
	ybRoleProvision(t, repo, container, services, ybRoleTaggedSchemaItems(t, repo, fromTag, services.names))

	applied := map[string]int{}
	for _, phase := range phases {
		pending := make([]map[string]any, 0, len(itemsByPhase[phase]))
		for _, item := range itemsByPhase[phase] {
			if compareSemver(item["version"].(string), fromTag) > 0 {
				pending = append(pending, item)
				applied[item["db"].(string)]++
			}
		}
		ybRoleMigrate(t, repo, container, phase, pending)
	}
	ybRoleRequireApplied(t, container, services.names, applied)
	if got := ybRoleQuery(t, container, "commodore", "SELECT count(*)::text FROM _migrations WHERE version = '"+release+"' AND phase = 'expand' AND seq = 6"); got != "1" {
		t.Fatalf("commodore %s expand 006 ledger rows = %s after upgrading from %s, want 1", release, got, fromTag)
	}
}

// TestYugabyteRoleMigrationRerunConvergesAfterPartialFailure applies commodore's v0.3.11 expand 019 to a colocated
// commodore database and makes its last statement fail after the statement before it dropped a trigger. The item must
// fail without a ledger row, and once the cause is removed its rerun must complete from the partially applied state
// and record the item, although the file drops that trigger without IF EXISTS.
func TestYugabyteRoleMigrationRerunConvergesAfterPartialFailure(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-rerun-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	services := ybRoleServices(t, "commodore")
	items, cleanup, err := BuildSchemaItemsForEngine(services.schemaDatabases, SQLEngineYugabyte)
	t.Cleanup(cleanup)
	if err != nil {
		t.Fatal(err)
	}
	ybRoleProvision(t, repo, container, services, items)
	if !services.colocated["commodore"] {
		t.Fatal("commodore is not declared colocated")
	}
	ybRoleQuery(t, container, "commodore", YugabyteMigrationLedgerDDL)

	expand, err := BuildMigrationItemsForEngine(services.schemaDatabases, "expand", ybRolePendingRelease(t), SQLEngineYugabyte)
	if err != nil {
		t.Fatal(err)
	}
	var item map[string]any
	for _, candidate := range expand {
		if candidate["version"] == "v0.3.11" && candidate["filename"] == "019_restream_media_authority_refresh.sql" {
			item = candidate
		}
	}
	if item == nil {
		t.Fatal("commodore v0.3.11 expand 019 is not offered")
	}
	tasks := `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: ysql_prereqs.yml
    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: migrate_item.yml
`
	// The file's last statement creates a trigger on the function below. Moving the function out of its name fails that
	// statement after the DROP TRIGGER before it, on the same table, has run; the triggers already bound to it keep it.
	const function = "commodore.live_stream_child_media_authority_changed()"
	ybRoleQuery(t, container, "commodore", "ALTER FUNCTION "+function+" RENAME TO live_stream_child_media_authority_changed_moved")
	state := func() string {
		return ybRoleQuery(t, container, "commodore", "SELECT (SELECT count(*) FROM pg_trigger WHERE tgname = 'trg_push_target_media_authority' AND tgrelid = 'commodore.push_targets'::regclass)::text || '|' || (SELECT count(*) FROM _migrations WHERE version = 'v0.3.11' AND phase = 'expand' AND seq = 19)::text")
	}
	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{"item": item}, tasks)
	if err == nil {
		t.Fatalf("the item succeeded although its trigger function was missing\n%s", ybRoleTail(output, 8000))
	}
	if got := state(); got != "0|0" {
		t.Fatalf("after the failed item, trigger|ledger = %s, want 0|0: the item must fail after dropping the trigger and before its ledger row\n%s", got, ybRoleTail(output, 8000))
	}

	ybRoleQuery(t, container, "commodore", "ALTER FUNCTION commodore.live_stream_child_media_authority_changed_moved() RENAME TO live_stream_child_media_authority_changed")
	output, err = ybRoleRunPlaybook(t, repo, container, map[string]any{"item": item}, tasks)
	if err != nil {
		t.Fatalf("rerun after the partial failure failed: %v\n%s", err, ybRoleTail(output, 8000))
	}
	if got := state(); got != "1|1" {
		t.Fatalf("after the rerun, trigger|ledger = %s, want 1|1", got)
	}
}

// TestYugabyteRoleMigrationReplaysOnlyTheStatementThatFailedRetryably applies an item whose second statement fails
// with a lock timeout (55P03) on its first execution and a serialization failure (40001) on its second, and succeeds on
// its third; the attempt count lives in a sequence, which no rollback resets. That statement is replayed, the
// statement before it ran once and is not repeated, and the item is recorded. The failures are raised by the
// statement itself: on the pinned engine, lock_timeout does not end a wait for a row lock.
func TestYugabyteRoleMigrationReplaysOnlyTheStatementThatFailedRetryably(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-retry-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	const database = "role_retry"
	ybRoleQuery(t, container, "yugabyte", "CREATE DATABASE "+database+" WITH COLOCATION = true")
	ybRoleQuery(t, container, database, "CREATE TABLE public.t (id BIGINT PRIMARY KEY, v INT)")
	ybRoleQuery(t, container, database, "CREATE TABLE public.applied (id BIGSERIAL PRIMARY KEY, note TEXT)")
	ybRoleQuery(t, container, database, "INSERT INTO public.t VALUES (1, 0)")
	ybRoleQuery(t, container, database, "CREATE SEQUENCE public.attempts")
	ybRoleQuery(t, container, database, YugabyteMigrationLedgerDDL)
	flaky := `DO $$
DECLARE attempt bigint := nextval('public.attempts');
BEGIN
  IF attempt = 1 THEN RAISE EXCEPTION 'injected lock timeout' USING ERRCODE = '55P03'; END IF;
  IF attempt = 2 THEN RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001'; END IF;
  UPDATE public.t SET v = 1 WHERE id = 1;
END $$`
	item := map[string]any{
		"db": database, "owner": "yugabyte", "version": "v0.0.1", "phase": "expand", "sequence": 1,
		"filename": "001_retry.sql", "checksum": "test", "transactional": true,
		"statements":           []string{"INSERT INTO public.applied (note) VALUES ('first statement')", flaky},
		"invalid_index_guards": []string{},
		"precheck_query":       "", "precheck_path": "",
	}
	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{"item": item}, `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: ysql_prereqs.yml
    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: migrate_item.yml
`)
	if err != nil {
		t.Fatalf("item failed although its statement succeeds on the third attempt: %v\n%s", err, ybRoleTail(output, 8000))
	}
	for _, code := range []string{"SQLSTATE 55P03, attempt 2 of 7", "SQLSTATE 40001, attempt 3 of 7"} {
		if !strings.Contains(output, code) {
			t.Fatalf("no replay reported for %q:\n%s", code, ybRoleTail(output, 8000))
		}
	}
	if got := ybRoleQuery(t, container, database, "SELECT (SELECT count(*) FROM public.applied)::text || '|' || (SELECT v FROM public.t WHERE id = 1)::text || '|' || (SELECT count(*) FROM _migrations)::text"); got != "1|1|1" {
		t.Fatalf("first statement runs|updated value|ledger rows = %s, want 1|1|1", got)
	}
}

// ybRoleServiceSet is the platform databases a test provisions, in their declared layouts, in the shapes the role's
// init and schema tasks and the migration item builders take.
type ybRoleServiceSet struct {
	names           []string
	schemaDatabases []SchemaDatabase
	databases       []map[string]any
	placements      []map[string]any
	colocated       map[string]bool
}

// ybRoleServices returns the named platform databases, or every one when none is named.
func ybRoleServices(t *testing.T, only ...string) ybRoleServiceSet {
	t.Helper()
	names := only
	if len(names) == 0 {
		names = releases.ServiceDatabaseNames()
	}
	set := ybRoleServiceSet{names: names, colocated: map[string]bool{}}
	for _, name := range names {
		colocated, err := YugabyteDatabaseColocated(name)
		if err != nil {
			t.Fatal(err)
		}
		set.colocated[name] = colocated
		set.schemaDatabases = append(set.schemaDatabases, SchemaDatabase{Name: name})
		set.databases = append(set.databases, map[string]any{
			"name": name, "owner": name, "password": "owner-" + name,
			"runtime_role": name + "_runtime", "runtime_password": "runtime-" + name, "colocated": colocated,
		})
		set.placements = append(set.placements, map[string]any{"name": name, "owner": name, "colocated": colocated})
	}
	return set
}

// ybRoleProvision creates the databases and applies the given baseline items through the role's init and schema tasks.
func ybRoleProvision(t *testing.T, repo, container string, services ybRoleServiceSet, schemaItems []map[string]any) {
	t.Helper()
	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{
		"yugabyte_databases":           services.databases,
		"yugabyte_database_placements": services.placements,
		"yugabyte_schema_items":        schemaItems,
	}, `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: init.yml
    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: schema.yml
`)
	if err != nil {
		t.Fatalf("yugabyte role init+schema failed: %v\n%s", err, ybRoleTail(output, 30000))
	}
}

// ybRoleMigrate applies one phase's items through the role's migrate.yml, which reads each ledger, reconciles
// ownership, and applies the pending items in order.
func ybRoleMigrate(t *testing.T, repo, container, phase string, items []map[string]any) {
	t.Helper()
	if len(items) == 0 {
		return
	}
	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{"yugabyte_migrate_items": items}, `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: migrate.yml
`)
	if err != nil {
		t.Fatalf("yugabyte role %s migrations (%d items) failed: %v\n%s", phase, len(items), err, ybRoleTail(output, 20000))
	}
	ybRoleRequireUnflooredApply(t, phase, items, output)
}

// ybRoleRequireUnflooredApply requires the fastest .notx.sql item of a phase to have applied in under 10s. Ansible
// sleeps one whole poll interval before it first checks an async job, so the poll interval is the least time any item
// takes, and every platform upgrade applies dozens of index builds that finish at once on small tables.
func ybRoleRequireUnflooredApply(t *testing.T, phase string, items []map[string]any, output string) {
	t.Helper()
	durations := ybRoleTaskDurations(output, "Apply migration (Yugabyte)")
	if len(durations) != len(items) {
		t.Fatalf("%s: %d timed Apply migration (Yugabyte) tasks for %d items\n%s", phase, len(durations), len(items), ybRoleTail(output, 8000))
	}
	fastest, fastestItem := time.Duration(-1), ""
	for i, item := range items {
		if transactional, _ := item["transactional"].(bool); transactional {
			continue
		}
		if fastest < 0 || durations[i] < fastest {
			fastest, fastestItem = durations[i], fmt.Sprintf("%s/%s", item["db"], item["filename"])
		}
	}
	if fastest >= 10*time.Second {
		t.Fatalf("%s: the fastest .notx.sql item, %s, took %s to apply: its poll interval, not its build, sets how long each index item takes", phase, fastestItem, fastest)
	}
}

// ybRoleProfileLine is the line ansible.posix.profile_tasks prints after each task header and the recap header; the
// duration in parentheses is that of the task before it.
var ybRoleProfileLine = regexp.MustCompile(`\((\d+):(\d{2}):(\d{2}\.\d+)\)\s+\d+:\d{2}:\d{2}\.\d+ \*+\s*$`)

// ybRoleTaskDurations returns, in run order, the duration of every run of the task called name in output.
func ybRoleTaskDurations(output, name string) []time.Duration {
	var durations []time.Duration
	last, previous, awaiting := "", "", false
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "TASK ["):
			previous, last, awaiting = last, strings.TrimSuffix(strings.SplitN(strings.TrimPrefix(line, "TASK ["), "] ", 2)[0], "]"), true
		case strings.HasPrefix(line, "PLAY RECAP"):
			previous, last, awaiting = last, "", true
		case awaiting:
			match := ybRoleProfileLine.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			awaiting = false
			if !strings.HasSuffix(previous, ": "+name) && previous != name {
				continue
			}
			duration, err := time.ParseDuration(match[1] + "h" + match[2] + "m" + match[3] + "s")
			if err == nil {
				durations = append(durations, duration)
			}
		}
	}
	return durations
}

// ybRoleRequireApplied requires each database's ledger to hold exactly the items applied to it and every index in
// it to be valid and ready.
func ybRoleRequireApplied(t *testing.T, container string, names []string, applied map[string]int) {
	t.Helper()
	for _, name := range names {
		// migrate.yml creates the ledger only in a database it applies something to.
		ledger := "0"
		if ybRoleQuery(t, container, name, "SELECT to_regclass('public._migrations') IS NOT NULL") == "t" {
			ledger = ybRoleQuery(t, container, name, "SELECT count(*) FROM _migrations")
		}
		invalid := ybRoleQuery(t, container, name, "SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND (NOT i.indisvalid OR NOT i.indisready)")
		if got, want := ledger+"|"+invalid, fmt.Sprintf("%d|0", applied[name]); got != want {
			t.Errorf("%s: ledger rows|invalid indexes = %s, want %s", name, got, want)
		}
	}
}

// ybRolePendingRelease is the newest release the catalog declares, which the migrations target.
func ybRolePendingRelease(t *testing.T) string {
	t.Helper()
	catalog, err := releases.CatalogOrError()
	if err != nil || len(catalog) == 0 {
		t.Fatalf("release catalog: %v (%d releases)", err, len(catalog))
	}
	return catalog[len(catalog)-1].Version
}

// ybRoleShippedTagBefore is the newest final vX.Y.Z tag reachable from HEAD that is older than release.
func ybRoleShippedTagBefore(t *testing.T, repo, release string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", repo, "tag", "--merged", "HEAD", "--sort=-v:refname").Output()
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	for _, tag := range strings.Fields(string(out)) {
		if releases.ValidateVersion(tag) == nil && releases.BaseVersion(tag) == tag && compareSemver(tag, release) < 0 {
			return tag
		}
	}
	t.Fatalf("no final vX.Y.Z tag older than %s is reachable from HEAD", release)
	return ""
}

// ybRoleTaggedSchemaItems renders each database's baseline as of tag, with the database's current layout, as schema
// items. A database the tag has no baseline for is created by the release from its current baseline.
func ybRoleTaggedSchemaItems(t *testing.T, repo, tag string, names []string) []map[string]any {
	t.Helper()
	dir := t.TempDir()
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		file := "pkg/database/sql/schema/" + name + ".sql"
		baseline, err := exec.CommandContext(t.Context(), "git", "-C", repo, "show", tag+":"+file).Output()
		if err != nil {
			current, readErr := os.ReadFile(filepath.Join(repo, file))
			if readErr != nil {
				t.Fatalf("%s has no baseline at %s and none now: %v", name, tag, readErr)
			}
			baseline = current
		}
		rendered, err := yugabyteNewSchemaBaselineSQLForSource(name, string(baseline))
		if err != nil {
			t.Fatalf("render %s baseline at %s: %v", name, tag, err)
		}
		path := filepath.Join(dir, name+".sql")
		if err = os.WriteFile(path, []byte(rendered), 0o600); err != nil {
			t.Fatal(err)
		}
		items = append(items, map[string]any{"db": name, "schema": name, "owner": name, "runtime_role": name + "_runtime", "src": filepath.ToSlash(path), "reapply": false})
	}
	return items
}

// TestYugabyteRoleMigrationRefusesAbortedConcurrentIndex applies a concurrent index migration item through the role's
// migrate_item.yml while roles are being created elsewhere on the cluster. Catalog churn can abort before the index
// exists or leave an invalid index that the engine's retry skips. Neither outcome may record the migration; the rerun
// creates the absent index or repairs the invalid one before recording the item.
func TestYugabyteRoleMigrationRefusesAbortedConcurrentIndex(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-migrate-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	const database = "role_migrate"
	ybRoleQuery(t, container, "yugabyte", "CREATE DATABASE "+database+" WITH COLOCATION = true")
	ybRoleQuery(t, container, database, "CREATE TABLE public.t (id BIGINT PRIMARY KEY, v INT)")
	ybRoleQuery(t, container, database, "INSERT INTO public.t SELECT g, g % 1000 FROM generate_series(1, 300000) AS g")
	ybRoleQuery(t, container, database, YugabyteMigrationLedgerDDL)
	item := map[string]any{
		"db": database, "owner": "yugabyte", "version": "v0.0.1", "phase": "expand", "sequence": 1,
		"filename": "001_t_v.notx.sql", "checksum": "test", "transactional": false,
		"statements":           []string{"CREATE INDEX CONCURRENTLY IF NOT EXISTS t_v ON public.t (v)"},
		"invalid_index_guards": []string{"public.t_v"},
		"precheck_query":       "", "precheck_path": "",
	}
	tasks := `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: ysql_prereqs.yml
    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: migrate_item.yml
`
	state := func() string {
		return ybRoleQuery(t, container, database, "SELECT coalesce((SELECT i.indisvalid::text FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = 't_v'), 'absent') || '|' || (SELECT count(*) FROM _migrations)::text")
	}

	stop := make(chan struct{})
	churned := make(chan int)
	go func() {
		created := 0
		for {
			select {
			case <-stop:
				churned <- created
				return
			default:
			}
			created++
			_ = exec.Command("docker", "exec", container, "/home/yugabyte/bin/ysqlsh", "-X", "-h", "127.0.0.1", "-qc",
				fmt.Sprintf("CREATE ROLE role_migrate_churn_%d", created)).Run()
			time.Sleep(200 * time.Millisecond)
		}
	}()
	output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{"item": item}, tasks)
	close(stop)
	created := <-churned
	if err == nil {
		t.Fatalf("the item succeeded while %d roles were created during its index build; index|ledger = %s\n%s", created, state(), ybRoleTail(output, 8000))
	}
	if got := state(); got != "false|0" && got != "absent|0" {
		t.Fatalf("after the refused item, index|ledger = %s, want false|0 or absent|0\n%s", got, ybRoleTail(output, 8000))
	} else if got == "absent|0" && !strings.Contains(output, "SQLSTATE 40001") {
		t.Fatalf("index creation failed before the expected catalog-conflict refusal:\n%s", ybRoleTail(output, 8000))
	} else if got == "false|0" && !strings.Contains(output, "SQLSTATE 40001") && !strings.Contains(output, "invalid index verification failed") {
		t.Fatalf("invalid index survived an unrelated failure:\n%s", ybRoleTail(output, 8000))
	}

	output, err = ybRoleRunPlaybook(t, repo, container, map[string]any{"item": item}, tasks)
	if err != nil {
		t.Fatalf("rerun without concurrent DDL failed: %v\n%s", err, ybRoleTail(output, 8000))
	}
	if got := state(); got != "true|1" {
		t.Fatalf("after the rerun, index|ledger = %s, want true|1", got)
	}
}

// TestYugabyteRoleBoundsRuntimeSessions provisions a database through the role's init.yml and proves the session
// limits it attaches to the runtime role: a runtime transaction left idle is ended and releases its row lock to the
// runtime writer queued behind it, a runtime statement is cancelled, and the superuser sessions migrations, backups,
// restores and relayout use, and the owner role, carry no limit. A rerun alters no role.
func TestYugabyteRoleBoundsRuntimeSessions(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-limits-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	services := ybRoleServices(t, "purser")
	initialize := func() string {
		t.Helper()
		output, err := ybRoleRunPlaybook(t, repo, container, map[string]any{
			"yugabyte_databases":           services.databases,
			"yugabyte_database_placements": services.placements,
		}, `    - ansible.builtin.include_role:
        name: frameworks.infra.yugabyte
        tasks_from: init.yml
`)
		if err != nil {
			t.Fatalf("yugabyte role init failed: %v\n%s", err, ybRoleTail(output, 20000))
		}
		return output
	}
	initialize()
	settings := ybRoleQuery(t, container, "yugabyte", "SELECT array_to_string(s.setconfig, ',') FROM pg_db_role_setting s JOIN pg_roles r ON r.oid = s.setrole WHERE r.rolname = 'purser_runtime' AND s.setdatabase = 0")
	if settings != "statement_timeout=60s,idle_in_transaction_session_timeout=60s" {
		t.Fatalf("purser_runtime settings = %q", settings)
	}
	rerun := initialize()
	if section := ybRoleTaskOutput(rerun, "Bound runtime role sessions"); strings.Contains(section, "changed:") {
		t.Fatalf("a rerun altered a runtime role that already carried its limits:\n%s", section)
	}

	for role, want := range map[string]string{"yugabyte": "0|0", "purser": "0|0", "purser_runtime": "1min|1min"} {
		if got := ybRoleSessionQuery(t, container, role, "SELECT current_setting('statement_timeout') || '|' || current_setting('idle_in_transaction_session_timeout')"); got != want {
			t.Errorf("%s session statement_timeout|idle_in_transaction_session_timeout = %s, want %s", role, got, want)
		}
	}

	ybRoleQuery(t, container, "purser", "CREATE TABLE public.stall_probe (id INT PRIMARY KEY, v INT NOT NULL)")
	ybRoleQuery(t, container, "purser", "INSERT INTO public.stall_probe VALUES (1, 0)")
	ybRoleQuery(t, container, "purser", "GRANT USAGE ON SCHEMA public TO purser_runtime")
	ybRoleQuery(t, container, "purser", "GRANT SELECT, UPDATE ON public.stall_probe TO purser_runtime")

	type session struct {
		output string
		err    error
		took   time.Duration
	}
	run := func(role, script string, delay time.Duration) <-chan session {
		done := make(chan session, 1)
		go func() {
			time.Sleep(delay)
			started := time.Now()
			command := exec.Command("docker", "exec", "-i", container, "/home/yugabyte/bin/ysqlsh", "-X", "-h", "127.0.0.1",
				"-U", role, "-d", "purser", "-v", "ON_ERROR_STOP=1", "-tA")
			command.Stdin = strings.NewReader(script)
			output, err := command.CombinedOutput()
			done <- session{output: string(output), err: err, took: time.Since(started)}
		}()
		return done
	}
	// The stalled transaction holds the row; the writer queues behind it; the long statements run meanwhile.
	stalled := run("purser_runtime", "BEGIN;\nUPDATE public.stall_probe SET v = 1 WHERE id = 1;\n\\! sleep 80\nSELECT 'stalled transaction survived';\n", 0)
	writer := run("purser_runtime", "UPDATE public.stall_probe SET v = 2 WHERE id = 1;\n", 10*time.Second)
	runtimeLong := run("purser_runtime", "SELECT pg_sleep(75);\n", 0)
	superuserLong := run("yugabyte", "SELECT pg_sleep(65);\nSELECT 'superuser statement finished';\n", 0)

	if result := <-stalled; result.err == nil || !strings.Contains(result.output, "idle-in-transaction") && !strings.Contains(result.output, "closed the connection") {
		t.Errorf("stalled runtime transaction was not ended (err=%v):\n%s", result.err, result.output)
	}
	if result := <-writer; result.err != nil || result.took > 60*time.Second {
		t.Errorf("runtime writer queued behind the stalled transaction: err=%v after %s\n%s", result.err, result.took, result.output)
	}
	if result := <-runtimeLong; result.err == nil || !strings.Contains(result.output, "statement timeout") {
		t.Errorf("runtime statement past its limit was not cancelled (err=%v after %s):\n%s", result.err, result.took, result.output)
	}
	if result := <-superuserLong; result.err != nil || !strings.Contains(result.output, "superuser statement finished") {
		t.Errorf("superuser statement was limited (err=%v after %s):\n%s", result.err, result.took, result.output)
	}
	if got := ybRoleQuery(t, container, "purser", "SELECT v FROM public.stall_probe WHERE id = 1"); got != "2" {
		t.Fatalf("stall_probe.v = %s, want the queued writer's 2 over the ended transaction's uncommitted 1", got)
	}
}

// TestYugabyteRoleOwnershipSurvivesConcurrentCatalogChange covers the role's ownership steps, the baseline one in
// schema.yml and the pre-migration one in migrate.yml, against catalog-version changes from another session, which the
// auto-analyze service makes at any moment after a baseline or migration wrote rows. Inside one transaction such a
// change followed by a breaking DDL makes the next catalog read fail; the control subtest pins that engine behaviour.
// Each step therefore plans its statements with one read and runs them one transaction each: the test runs the
// rendered plan, raises the catalog version before every planned statement, and requires every relation, function and
// procedure of the schema to reach the owner role.
func TestYugabyteRoleOwnershipSurvivesConcurrentCatalogChange(t *testing.T) {
	repo := ybRoleRepo(t)
	container := fmt.Sprintf("fw-yb-role-ownership-%d-%d", os.Getpid(), time.Now().UnixNano())
	ybRoleStartEngine(t, repo, container)

	ybRoleQuery(t, container, "yugabyte", "CREATE ROLE app_owner LOGIN")
	ybRoleQuery(t, container, "yugabyte", "CREATE DATABASE ownership_probe")
	ybRoleQuery(t, container, "ownership_probe", "CREATE TABLE public.catalog_bump (id INT PRIMARY KEY)")
	const bump = "\\! /home/yugabyte/bin/ysqlsh -X -h 127.0.0.1 -d ownership_probe -v ON_ERROR_STOP=1 -qc 'ANALYZE public.catalog_bump'\n"
	session := func(script string) (string, error) {
		command := exec.Command("docker", "exec", "-i", container, "/home/yugabyte/bin/ysqlsh", "-X", "-h", "127.0.0.1",
			"-d", "ownership_probe", "-v", "ON_ERROR_STOP=1", "-qtA")
		command.Stdin = strings.NewReader(script)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	fixture := func(t *testing.T) {
		t.Helper()
		ybRoleQuery(t, container, "ownership_probe", `DROP SCHEMA IF EXISTS app CASCADE;
CREATE SCHEMA app;
CREATE TABLE app.accounts (id SERIAL PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE app.events (id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, account_id INT NOT NULL);
CREATE SEQUENCE app.invoice_numbers;
CREATE VIEW app.account_names AS SELECT id, name FROM app.accounts;
CREATE FUNCTION app.account_count() RETURNS BIGINT LANGUAGE sql AS 'SELECT count(*) FROM app.accounts';
CREATE PROCEDURE app.touch_accounts() LANGUAGE sql AS 'UPDATE app.accounts SET name = name';
INSERT INTO public.catalog_bump VALUES (1) ON CONFLICT DO NOTHING`)
	}

	t.Run("control", func(t *testing.T) {
		fixture(t)
		output, err := session("BEGIN;\nSELECT count(*) FROM pg_namespace;\n" + bump +
			"ALTER SCHEMA app OWNER TO app_owner;\nSELECT count(*) FROM pg_class WHERE relnamespace = 'app'::regnamespace;\nCOMMIT;\n")
		if err == nil || !strings.Contains(output, "MISMATCHED_SCHEMA") {
			t.Fatalf("a catalog read after a concurrent catalog change and a breaking DDL in one transaction did not fail with MISMATCHED_SCHEMA (err=%v):\n%s", err, output)
		}
	})

	tasks := filepath.Join(repo, "ansible", "collections", "ansible_collections", "frameworks", "infra", "roles", "yugabyte", "tasks")
	if runtime := ybRoleQueryTask(t, filepath.Join(tasks, "schema.yml"), "Grant least-privilege runtime access to application schema"); runtime["autocommit"] != true {
		t.Errorf("schema.yml runtime grants must run one statement per transaction (autocommit: true)")
	}
	placeholder := regexp.MustCompile(`'\{\{ *[a-z_]+\.(schema|owner)\b[^}]*\}\}'`)
	for _, step := range []struct{ file, plan, apply string }{
		{"schema.yml", "Plan baseline schema ownership changes", "Grant baseline schema ownership to application role"},
		{"migrate.yml", "Plan application schema ownership before migrations (Yugabyte)", "Reconcile application schema ownership before migrations (Yugabyte)"},
	} {
		t.Run(step.file, func(t *testing.T) {
			apply := ybRoleQueryTask(t, filepath.Join(tasks, step.file), step.apply)
			if query, _ := apply["query"].(string); apply["autocommit"] != true || !strings.Contains(query, "query_result") {
				t.Fatalf("%s %q must run the planned statements one per transaction (autocommit: true, query from the plan)", step.file, step.apply)
			}
			planQuery, _ := ybRoleQueryTask(t, filepath.Join(tasks, step.file), step.plan)["query"].(string)
			plan := placeholder.ReplaceAllStringFunc(planQuery, func(match string) string {
				if placeholder.FindStringSubmatch(match)[1] == "schema" {
					return "'app'"
				}
				return "'app_owner'"
			})
			if plan == "" || strings.Contains(plan, "{{") {
				t.Fatalf("%s %q keeps a template expression after substitution:\n%s", step.file, step.plan, plan)
			}
			fixture(t)
			statements := strings.Split(ybRoleQuery(t, container, "ownership_probe", plan), "\n")
			if len(statements) < 6 || !strings.HasPrefix(statements[0], "ALTER SCHEMA") {
				t.Fatalf("%s plan = %q, want ALTER SCHEMA first and every fixture object", step.file, statements)
			}
			var script strings.Builder
			for _, statement := range statements {
				script.WriteString(bump + statement + ";\n")
			}
			if output, err := session(script.String()); err != nil {
				t.Fatalf("%s planned statements failed under concurrent catalog changes: %v\n%s", step.file, err, output)
			}

			notOwned := ybRoleQuery(t, container, "ownership_probe", `SELECT coalesce(string_agg(name, ', ' ORDER BY name), '') FROM (
  SELECT 'schema app' AS name FROM pg_namespace WHERE nspname = 'app' AND nspowner <> 'app_owner'::regrole
  UNION ALL
  SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'app' AND c.relkind IN ('r', 'v', 'S') AND c.relowner <> 'app_owner'::regrole
  UNION ALL
  SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
   WHERE n.nspname = 'app' AND p.proowner <> 'app_owner'::regrole
) objects`)
			if notOwned != "" {
				t.Fatalf("%s ownership step left objects with another owner: %s", step.file, notOwned)
			}
		})
	}
}

// ybRoleQueryTask returns the arguments of the community.postgresql.postgresql_query task named name in a role task
// file.
func ybRoleQueryTask(t *testing.T, path, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tasks []map[string]any
	if err = yaml.Unmarshal(raw, &tasks); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	for _, task := range tasks {
		if task["name"] != name {
			continue
		}
		module, ok := task["community.postgresql.postgresql_query"].(map[string]any)
		if !ok {
			t.Fatalf("%s: task %q is not a postgresql_query task", path, name)
		}
		return module
	}
	t.Fatalf("%s: task %q not found", path, name)
	return nil
}

// ybRoleSessionQuery runs sql in a session that logs in as role.
func ybRoleSessionQuery(t *testing.T, container, role, sql string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", container, "/home/yugabyte/bin/ysqlsh", "-X", "-h", "127.0.0.1",
		"-U", role, "-d", "purser", "-v", "ON_ERROR_STOP=1", "-tAc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", role, err, out)
	}
	return strings.TrimSpace(string(out))
}

// ybRoleTaskOutput returns the lines ansible-playbook printed for the task named name, up to the next task.
func ybRoleTaskOutput(output, name string) string {
	start := strings.Index(output, ": "+name+"]")
	if start < 0 {
		return ""
	}
	section := output[start:]
	if end := strings.Index(section[1:], "\nTASK ["); end >= 0 {
		section = section[:end+1]
	}
	return section
}

// ybRoleRepo returns the repository root after checking the tools the role tests drive are present.
func ybRoleRepo(t *testing.T) string {
	t.Helper()
	repo, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, lookErr := exec.LookPath(ybRolePlaybookBinary()); lookErr != nil {
		t.Fatalf("%s not found: %v", ybRolePlaybookBinary(), lookErr)
	}
	for _, collection := range []string{"community/postgresql", "community/docker", "ansible/posix"} {
		if _, statErr := os.Stat(filepath.Join(repo, "ansible", ".cache", "collections", "ansible_collections", collection)); statErr != nil {
			t.Fatalf("%s is not installed under ansible/.cache/collections; run make ansible-galaxy-install", strings.ReplaceAll(collection, "/", "."))
		}
	}
	return repo
}

func ybRolePlaybookBinary() string {
	if binary := os.Getenv("FRAMEWORKS_ANSIBLE_PLAYBOOK"); binary != "" {
		return binary
	}
	return "ansible-playbook"
}

// ybRoleRunPlaybook runs tasks against the engine container with the repository's ansible.cfg and collections. The
// extra vars carry the connection the role uses and are merged with vars.
func ybRoleRunPlaybook(t *testing.T, repo, container string, vars map[string]any, tasks string) (string, error) {
	t.Helper()
	extraVars := map[string]any{
		"yugabyte_ysql_port":          5433,
		"yugabyte_superuser_role":     "yugabyte",
		"yugabyte_superuser_password": "",
		// The engine image is AlmaLinux 8, whose python3-psycopg2 serves the platform Python rather than the
		// interpreter Ansible runs modules with.
		"yugabyte_postgresql_python_packages_by_family": map[string][]string{"RedHat": {"python3.11-psycopg2"}},
	}
	for key, value := range vars {
		extraVars[key] = value
	}
	work := t.TempDir()
	encoded, err := json.Marshal(extraVars)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"vars.json":     string(encoded),
		"inventory.ini": container + " ansible_connection=community.docker.docker ansible_python_interpreter=/usr/bin/python3.11\n",
		"playbook.yml":  "- hosts: all\n  gather_facts: true\n  tasks:\n" + tasks,
	}
	for name, content := range files {
		if err = os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	run := exec.CommandContext(ctx, ybRolePlaybookBinary(), "-i", filepath.Join(work, "inventory.ini"),
		"-e", "@"+filepath.Join(work, "vars.json"), filepath.Join(work, "playbook.yml"))
	run.Dir = work
	run.Env = append(os.Environ(),
		"ANSIBLE_CONFIG="+filepath.Join(repo, "ansible", "ansible.cfg"),
		"ANSIBLE_COLLECTIONS_PATH="+filepath.Join(repo, "ansible", "collections")+string(os.PathListSeparator)+
			filepath.Join(repo, "ansible", ".cache", "collections"),
		"ANSIBLE_NOCOLOR=1",
		"ANSIBLE_CALLBACKS_ENABLED=ansible.posix.profile_tasks",
	)
	var output bytes.Buffer
	run.Stdout, run.Stderr = &output, &output
	err = run.Run()
	return output.String(), err
}

// ybRoleStartEngine starts the pinned contract engine with the production tserver flag that changes behaviour and
// its YSQL listener on 127.0.0.1, where the role connects, and links /opt/yugabyte/current to the image's release.
func ybRoleStartEngine(t *testing.T, repo, container string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repo, "config", "schema-contract-engines.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var engines struct {
		ContractEngines []struct {
			Name   string `yaml:"name"`
			Image  string `yaml:"image"`
			Digest string `yaml:"digest"`
		} `yaml:"contract_engines"`
	}
	if err = yaml.Unmarshal(raw, &engines); err != nil {
		t.Fatal(err)
	}
	image := ""
	for _, engine := range engines.ContractEngines {
		if engine.Name == "yugabyte" && engine.Image != "" && engine.Digest != "" {
			image = engine.Image + "@" + engine.Digest
		}
	}
	if image == "" {
		t.Fatal("config/schema-contract-engines.yaml pins no yugabyte image")
	}
	image = ybRoleEngineImage(t, image)
	t.Cleanup(func() {
		if out, rmErr := exec.Command("docker", "rm", "-f", container).CombinedOutput(); rmErr != nil {
			t.Logf("remove %s: %v: %s", container, rmErr, out)
		}
	})
	// Ansible reaches the container through docker exec and the role connects to YSQL on its loopback, so the engine
	// runs without a network: a role task or fixture step that fetches packages fails at once instead of waiting on
	// a package mirror.
	if out, runErr := exec.Command("docker", "run", "-d", "--name", container, "--hostname", container,
		"--network", "none", "--tmpfs", "/var/lib/frameworks-yugabyte-role-data", image, "bash", "-c",
		"exec bin/yugabyted start --background=false --ui=false --callhome=false --base_dir=/var/lib/frameworks-yugabyte-role-data --advertise_address=127.0.0.1 --tserver_flags=yb_enable_read_committed_isolation=true",
	).CombinedOutput(); runErr != nil {
		t.Fatalf("start %s: %v: %s", container, runErr, out)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if exec.Command("docker", "exec", container, "/home/yugabyte/bin/ysqlsh", "-h", "127.0.0.1", "-tAc", "SELECT 1").Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", "--tail", "60", container).CombinedOutput()
			t.Fatalf("%s did not accept YSQL connections within 3 minutes:\n%s", container, logs)
		}
		time.Sleep(2 * time.Second)
	}
	if out, linkErr := exec.Command("docker", "exec", container, "sh", "-c",
		"mkdir -p /opt/yugabyte && ln -sfn /home/yugabyte /opt/yugabyte/current").CombinedOutput(); linkErr != nil {
		t.Fatalf("link the selected release in %s: %v: %s", container, linkErr, out)
	}
}

var ybRoleEngineImageOnce struct {
	sync.Once
	ref string
	err error
}

// ybRoleEngineImage returns the image the role contracts run the engine from: the pinned engine image with the
// role's psycopg2 prerequisite installed and the package metadata it was installed from kept as never expiring. The
// pinned image already ships python3.11, the interpreter Ansible runs modules with, so the role's package task finds
// its packages installed and resolves them without a mirror. The image is built once per test binary, and not at
// all while a host still has the tag, which names the Dockerfile's content; only that build fetches packages.
func ybRoleEngineImage(t *testing.T, pinned string) string {
	t.Helper()
	ybRoleEngineImageOnce.Do(func() {
		dockerfile := "FROM " + pinned + "\n" +
			"RUN dnf -y --setopt=install_weak_deps=False install python3.11-psycopg2 \\\n" +
			" && sed -i '/^metadata_expire=/d' /etc/yum.repos.d/*.repo \\\n" +
			" && echo 'metadata_expire=-1' >> /etc/dnf/dnf.conf\n"
		sum := sha256.Sum256([]byte(dockerfile))
		ref := "frameworks-yugabyte-role-engine:" + hex.EncodeToString(sum[:8])
		if exec.Command("docker", "image", "inspect", ref).Run() == nil {
			ybRoleEngineImageOnce.ref = ref
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		build := exec.CommandContext(ctx, "docker", "build", "--progress=plain", "-t", ref, "-")
		build.Stdin = strings.NewReader(dockerfile)
		if out, err := build.CombinedOutput(); err != nil {
			ybRoleEngineImageOnce.err = fmt.Errorf("build %s: %w: %s", ref, err, ybRoleTail(string(out), 4000))
			return
		}
		ybRoleEngineImageOnce.ref = ref
	})
	if ybRoleEngineImageOnce.err != nil {
		t.Fatal(ybRoleEngineImageOnce.err)
	}
	return ybRoleEngineImageOnce.ref
}

func ybRoleQuery(t *testing.T, container, database, sql string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", container, "/home/yugabyte/bin/ysqlsh", "-X", "-h", "127.0.0.1",
		"-d", database, "-v", "ON_ERROR_STOP=1", "-tAc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", database, err, out)
	}
	return strings.TrimSpace(string(out))
}

func ybRoleTail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return "...\n" + s[len(s)-limit:]
}
