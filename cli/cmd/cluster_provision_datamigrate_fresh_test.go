package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/preflight"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/spf13/cobra"
)

const periscopeAttributionID = "periscope_viewer_serving_attribution_v0_3_15"

// pendingCatalogRelease is the newest release the embedded catalog declares: the one `cluster provision` installs.
func pendingCatalogRelease(t *testing.T) ([]releases.Release, string) {
	t.Helper()
	catalog, err := loadReleaseCatalog()
	if err != nil {
		t.Fatalf("load release catalog: %v", err)
	}
	if len(catalog) == 0 {
		t.Fatal("release catalog is empty")
	}
	return catalog, catalog[len(catalog)-1].Version
}

// databaseState returns, for every service that owns a catalog database, the state its database holds: the baseline
// floor, the recorded creating release, and the given _data_migrations rows.
func databaseState(created string, rows map[string]string) func(service string) (dbMigrationState, error) {
	return func(service string) (dbMigrationState, error) {
		db, ok := releases.ServiceDatabaseLookup(service)
		if !ok {
			return dbMigrationState{hasDB: false}, nil
		}
		return dbMigrationState{
			hasDB:   true,
			floors:  map[string]string{db: releases.SchemaMigrationFloor()},
			created: map[string]string{db: created},
			ledgers: map[string]provisioner.DataMigrationLedger{db: {Exists: true, Statuses: rows}},
		}, nil
	}
}

func inWindowRequirements(t *testing.T, catalog []releases.Release, target string) int {
	t.Helper()
	count := 0
	for _, r := range preflight.CatalogRequirements(catalog, target) {
		if releases.BaseVersion(r.IntroducedIn) != releases.BaseVersion(target) {
			count++
		}
	}
	if count == 0 {
		t.Fatalf("the catalog declares no earlier-release data migration before %s; this test proves nothing", target)
	}
	return count
}

// TestProvisionGate_DatabasesCreatedByThisReleasePass reproduces a new install: every service database was just created
// from the current baseline, so it carries the baseline floor, records the release being installed, and has an empty
// _data_migrations ledger. No earlier-release data migration has anything to convert there, so none may block.
func TestProvisionGate_DatabasesCreatedByThisReleasePass(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	inWindowRequirements(t, catalog, target)
	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default"}, databaseState(target, map[string]string{}))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 0 {
		t.Fatalf("a new install of %s is refused by %d data migration(s) it has nothing to convert for:\n%s", target, len(blockers), formatBlockers(blockers))
	}
}

// TestProvisionGate_RCInstallCountsAsItsRelease pins that a database created by a release candidate counts as created
// by that release.
func TestProvisionGate_RCInstallCountsAsItsRelease(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	rc := releases.BaseVersion(target) + "-rc1"
	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, rc, []string{"periscope-default"}, databaseState(rc, map[string]string{}))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 0 {
		t.Fatalf("a new install of %s is refused:\n%s", rc, formatBlockers(blockers))
	}
}

// TestProvisionGate_DatabasesWithoutCreatingReleaseStillBlock pins that the exemption needs the record: a database that
// predates it (an existing cluster) with an empty ledger is still refused for every earlier-release migration.
func TestProvisionGate_DatabasesWithoutCreatingReleaseStillBlock(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	want := inWindowRequirements(t, catalog, target)
	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default"}, databaseState("", map[string]string{}))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != want {
		t.Fatalf("an existing database with an empty ledger: %d blocker(s), want all %d earlier-release migrations:\n%s", len(blockers), want, formatBlockers(blockers))
	}
}

// TestProvisionGate_OlderCreatingReleaseChecksLaterMigrations pins that a database created by an older release is
// exempt only from migrations of that release and earlier: a later one must be completed in its ledger.
func TestProvisionGate_OlderCreatingReleaseChecksLaterMigrations(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default"}, databaseState("v0.3.14", map[string]string{}))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) == 0 {
		t.Fatal("a database created by v0.3.14 with an empty ledger passed; its v0.3.15 migrations must still block")
	}
	for _, b := range blockers {
		if releases.CompareSemver(releases.BaseVersion(b.Requirement.IntroducedIn), "v0.3.14") <= 0 {
			t.Errorf("%s (introduced %s) blocked a database created by v0.3.14", b.Requirement.ID, b.Requirement.IntroducedIn)
		}
	}
}

func TestCreatedAtOrAfterAll(t *testing.T) {
	cases := []struct {
		name       string
		introduced string
		created    map[string]string
		want       bool
	}{
		{"created by the migration's release", "v0.3.15", map[string]string{"db": "v0.3.15"}, true},
		{"created by a later release", "v0.3.15", map[string]string{"db": "v0.3.18"}, true},
		{"created by that release's candidate", "v0.3.18", map[string]string{"db": "v0.3.18-rc2"}, true},
		{"created by an earlier release", "v0.3.15", map[string]string{"db": "v0.3.14"}, false},
		{"no recorded release", "v0.3.15", map[string]string{"db": ""}, false},
		{"no owning database", "v0.3.15", map[string]string{}, false},
		{"every owning database must qualify", "v0.3.15", map[string]string{"a": "v0.3.18", "b": ""}, false},
	}
	for _, tc := range cases {
		if got := createdAtOrAfterAll(tc.introduced, tc.created); got != tc.want {
			t.Errorf("%s: createdAtOrAfterAll(%q, %v) = %v, want %v", tc.name, tc.introduced, tc.created, got, tc.want)
		}
	}
}

// TestProvisionGate_MeteringSourceMigrationReadsItsSourceKey reproduces an existing cluster that completed Periscope's
// per-source migration: periscope-metering records it as <id>@<METERING_SOURCE_ID>, never under the plain id.
func TestProvisionGate_MeteringSourceMigrationReadsItsSourceKey(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	rows := map[string]string{}
	for _, r := range preflight.CatalogRequirements(catalog, target) {
		if r.ID != periscopeAttributionID {
			rows[r.ID] = string(datamigrate.StatusCompleted)
		}
	}
	rows[periscopeAttributionID+"@periscope-default"] = string(datamigrate.StatusCompleted)

	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default"}, databaseState("", rows))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 0 {
		t.Fatalf("an existing cluster that completed every migration is refused:\n%s", formatBlockers(blockers))
	}

	blockers, err = provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default", "periscope-eu"}, databaseState("", rows))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 1 || blockers[0].Requirement.ID != periscopeAttributionID {
		t.Fatalf("a second metering source that never ran the migration must block it alone, got:\n%s", formatBlockers(blockers))
	}

	delete(rows, periscopeAttributionID+"@periscope-default")
	rows[periscopeAttributionID] = string(datamigrate.StatusCompleted)
	blockers, err = provisionDataMigrationBlockers(context.Background(), catalog, target, []string{"periscope-default"}, databaseState("", rows))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 1 {
		t.Fatalf("a plain-id row is not the source's state; the migration must block, got:\n%s", formatBlockers(blockers))
	}
}

// TestProvisionGate_NoMeteringDeploySkipsPerSourceMigration pins that a manifest without periscope-metering has no
// source whose state could be checked, so the per-source migration does not block it.
func TestProvisionGate_NoMeteringDeploySkipsPerSourceMigration(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	rows := map[string]string{}
	for _, r := range preflight.CatalogRequirements(catalog, target) {
		if r.ID != periscopeAttributionID {
			rows[r.ID] = string(datamigrate.StatusCompleted)
		}
	}
	blockers, err := provisionDataMigrationBlockers(context.Background(), catalog, target, nil, databaseState("", rows))
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(blockers) != 0 {
		t.Fatalf("no metering deploy is planned, yet:\n%s", formatBlockers(blockers))
	}
}

func TestCatalogKeysPeriscopeAttributionPerMeteringSource(t *testing.T) {
	catalog, _ := pendingCatalogRelease(t)
	ids := dataMigrationStateIDs(catalog, []string{"periscope-default"})
	got := ids[dataMigrationKey("periscope-metering", periscopeAttributionID)]
	if len(got) != 1 || got[0] != periscopeAttributionID+"@periscope-default" {
		t.Fatalf("state ids for %s = %v, want [%s@periscope-default]", periscopeAttributionID, got, periscopeAttributionID)
	}
}

func TestPlannedMeteringSources(t *testing.T) {
	plan := &orchestrator.ExecutionPlan{AllTasks: []*orchestrator.Task{
		{Name: "periscope-metering@a", ServiceID: "periscope-metering", Host: "a"},
		{Name: "periscope-metering@b", ServiceID: "periscope-metering", Host: "b"},
		{Name: "commodore@a", ServiceID: "commodore", Host: "a"},
	}}
	env := map[string]string{"periscope-metering@a": "periscope-default", "periscope-metering@b": " periscope-default "}
	render := func(task *orchestrator.Task) (map[string]string, error) {
		if task.ServiceID != "periscope-metering" {
			t.Fatalf("rendered %s; only periscope-metering tasks carry a metering source", task.Name)
		}
		return map[string]string{"METERING_SOURCE_ID": env[task.Name]}, nil
	}
	sources, err := plannedMeteringSources(plan, render)
	if err != nil {
		t.Fatalf("plannedMeteringSources: %v", err)
	}
	if strings.Join(sources, ",") != "periscope-default" {
		t.Fatalf("sources = %v, want [periscope-default]", sources)
	}

	env["periscope-metering@b"] = ""
	if _, err := plannedMeteringSources(plan, render); err == nil {
		t.Fatal("a metering deploy without METERING_SOURCE_ID must be refused")
	}
}

// createdDatabaseRunHarness stubs the created-release read, the deployed binaries' state and their runs.
type createdDatabaseRunHarness struct {
	created  string
	statuses map[string]datamigrate.Status
	runs     []string
	runErr   error
}

func (h *createdDatabaseRunHarness) install(t *testing.T) {
	t.Helper()
	origRead, origSource, origRun := readCreatedReleasesFn, priorDataMigrationSourceFn, runDataMigrateRemoteFn
	t.Cleanup(func() {
		readCreatedReleasesFn, priorDataMigrationSourceFn, runDataMigrateRemoteFn = origRead, origSource, origRun
	})
	readCreatedReleasesFn = func(_ context.Context, _ *resolvedCluster, _ *ssh.Pool, dbName string) (map[string]string, error) {
		return map[string]string{dbName: h.created}, nil
	}
	priorDataMigrationSourceFn = func(*ssh.Pool, *inventory.Manifest) datamigrate.StateSource {
		return func(_ context.Context, service, id string) datamigrate.LiveStatus {
			status, ok := h.statuses[id]
			if !ok {
				status = datamigrate.StatusPending
			}
			return datamigrate.LiveStatus{ID: id, Service: service, Status: status}
		}
	}
	runDataMigrateRemoteFn = func(_ *cobra.Command, _ *resolvedCluster, service string, args []string) error {
		if h.runErr != nil {
			return h.runErr
		}
		h.runs = append(h.runs, service+" "+strings.Join(args, " "))
		h.statuses[args[2]] = datamigrate.StatusCompleted
		return nil
	}
}

func runCreatedDatabaseMigrationsForTest(t *testing.T, target string) error {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetOut(&strings.Builder{})
	return runCreatedDatabaseDataMigrations(context.Background(), cmd, &resolvedCluster{Manifest: &inventory.Manifest{}}, nil, target)
}

// TestRunCreatedDatabaseDataMigrations_RecordsEveryExemptedMigration pins that after deploying onto new databases,
// provisioning runs each migration the pre-deploy gate exempted, so the postdeploy gate reads it completed.
func TestRunCreatedDatabaseDataMigrations_RecordsEveryExemptedMigration(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	h := &createdDatabaseRunHarness{created: target, statuses: map[string]datamigrate.Status{}}
	h.install(t)
	if err := runCreatedDatabaseMigrationsForTest(t, target); err != nil {
		t.Fatalf("run: %v", err)
	}
	reqs := preflight.CatalogRequirements(catalog, target)
	if len(h.runs) != len(reqs) {
		t.Fatalf("ran %d migration(s), want every one of the %d required up to %s: %v", len(h.runs), len(reqs), target, h.runs)
	}
	for _, r := range reqs {
		if h.statuses[r.ID] != datamigrate.StatusCompleted {
			t.Errorf("%s.%s was not run", r.Service, r.ID)
		}
	}

	h.runs = nil
	if err := runCreatedDatabaseMigrationsForTest(t, target); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(h.runs) != 0 {
		t.Fatalf("completed migrations ran again: %v", h.runs)
	}
}

// TestRunCreatedDatabaseDataMigrations_LeavesExistingDatabasesAlone pins that a database without the record (or created
// by an older release than a migration) keeps that migration with the operator: provisioning runs nothing for it.
func TestRunCreatedDatabaseDataMigrations_LeavesExistingDatabasesAlone(t *testing.T) {
	_, target := pendingCatalogRelease(t)
	for _, created := range []string{"", "v0.2.0"} {
		h := &createdDatabaseRunHarness{created: created, statuses: map[string]datamigrate.Status{}}
		h.install(t)
		if err := runCreatedDatabaseMigrationsForTest(t, target); err != nil {
			t.Fatalf("created=%q: %v", created, err)
		}
		if len(h.runs) != 0 {
			t.Fatalf("created=%q: ran %v on a database that may hold rows older code wrote", created, h.runs)
		}
	}
}

func TestRunCreatedDatabaseDataMigrations_RefusesAPausedMigration(t *testing.T) {
	catalog, target := pendingCatalogRelease(t)
	reqs := preflight.CatalogRequirements(catalog, target)
	h := &createdDatabaseRunHarness{created: target, statuses: map[string]datamigrate.Status{reqs[0].ID: datamigrate.StatusPaused}}
	h.install(t)
	err := runCreatedDatabaseMigrationsForTest(t, target)
	if err == nil || !strings.Contains(err.Error(), reqs[0].ID) {
		t.Fatalf("a paused migration must stop provisioning and be named, got %v", err)
	}
	if len(h.runs) != 0 {
		t.Fatalf("ran %v before refusing", h.runs)
	}

	h = &createdDatabaseRunHarness{created: target, statuses: map[string]datamigrate.Status{}, runErr: errors.New("boom")}
	h.install(t)
	if err := runCreatedDatabaseMigrationsForTest(t, target); err == nil {
		t.Fatal("a failed run must stop provisioning")
	}
}
