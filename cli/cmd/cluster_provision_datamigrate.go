package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/preflight"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/spf13/cobra"
)

// dbMigrationState is the per-service durable evidence the provision data-migration gate reads once: the
// `_schema_baseline` floor each owning physical database was BORN at, and the `_data_migrations` completion ledger.
// hasDB is false when the service owns no catalog database (fail closed — its state cannot be verified).
type dbMigrationState struct {
	floors map[string]string
	// created is the release that created each owning database from its baseline ("" when none is recorded).
	created map[string]string
	ledgers map[string]provisioner.DataMigrationLedger
	hasDB   bool
}

// runProvisionDataMigrationPreflight is the release-level data-migration gate for `cluster provision`. It runs AFTER
// the in-cell database has been initialized (its baseline schema applied) and BEFORE applications deploy, so it can read
// durable evidence from the database itself rather than infer freshness from engine/database absence. Fresh-vs-preserved
// is decided by `_schema_baseline` provenance (mirroring the schema below-floor guard): a data migration introduced
// strictly below the owning database's baseline floor was FOLDED into the baseline the database was born from, so a
// baseline-born (fresh) database is exempt from it; every other required migration must be completed in `_data_migrations`
// on the (preserved) database. datamigrate.PreDeployBlockers still applies the release-window selection to the survivors.
// A catalog with no declared data migrations (the case today) is a no-op.
//
// dbInfraPending reports that a database-infrastructure task is scheduled in the same or a later batch than the point
// this gate runs (PhaseAll). Because the planner only orders a DB-backed application behind its OWN database task, a
// manifest could co-schedule a DB-less application with unfinished database infrastructure. This fails closed LAZILY:
// the refusal lives inside the per-service state read, which PreDeployBlockers invokes only for an IN-WINDOW migration
// that genuinely needs database I/O — so a deploy whose in-window set is empty (all requirements target-line or
// not-yet-due, excluded by the window BEFORE any read) is never refused merely because the catalog is non-empty. NOTE:
// an in-window migration that WOULD be folded is NOT exempt from this refusal — folding is decided from the baseline
// floor, which is precisely the database read dbInfraPending precludes, so the gate fails closed rather than guess.
//
// meteringSources are the METERING_SOURCE_ID values the planned periscope-metering deploys use: a migration the catalog
// keys per metering source must be completed as <id>@<source> for each of them.
func runProvisionDataMigrationPreflight(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, targetVersion string, dbInfraPending bool, meteringSources []string) error {
	out := cmd.OutOrStdout()
	catalog, err := loadReleaseCatalog()
	if err != nil {
		return fmt.Errorf("[provision] embedded release catalog failed to load: %w; refusing (cannot verify prior data migrations)", err)
	}
	reqs := preflight.CatalogRequirements(catalog, targetVersion)
	if len(reqs) == 0 {
		fmt.Fprintf(out, "[provision] no required data migrations declared up to %s.\n", targetVersion)
		return nil
	}

	// One read per owning service, cached: baseline floors + completion ledgers from the initialized databases. Only
	// executed when the state source is invoked for an in-window requirement — so the dbInfraPending refusal below fires
	// ONLY when an in-window migration actually needs database I/O, never merely because catalog requirements exist.
	cache := map[string]dbMigrationState{}
	stateFor := func(service string) (dbMigrationState, error) {
		if s, ok := cache[service]; ok {
			return s, nil
		}
		if dbInfraPending {
			return dbMigrationState{}, fmt.Errorf("database infrastructure is scheduled in the same or a later batch as the first application, so database initialization is not guaranteed complete before this gate; order the database tasks ahead of applications (the planner should model DB init as an explicit barrier)")
		}
		dbName, ok := releases.ServiceDatabaseLookup(service)
		if !ok {
			s := dbMigrationState{hasDB: false}
			cache[service] = s
			return s, nil
		}
		floors, fErr := readProvisionBaselineValues(ctx, rc, sshPool, manifest, dbName, provisioner.ReadPostgresBaselineFloors)
		if fErr != nil {
			return dbMigrationState{}, fErr
		}
		created, cErr := readProvisionBaselineValues(ctx, rc, sshPool, manifest, dbName, provisioner.ReadPostgresBaselineCreatedReleases)
		if cErr != nil {
			return dbMigrationState{}, cErr
		}
		ledgers, lErr := readProvisionDataMigrationLedgers(ctx, rc, sshPool, manifest, dbName)
		if lErr != nil {
			return dbMigrationState{}, lErr
		}
		s := dbMigrationState{floors: floors, created: created, ledgers: ledgers, hasDB: true}
		cache[service] = s
		return s, nil
	}

	blockers, err := provisionDataMigrationBlockers(ctx, catalog, targetVersion, meteringSources, stateFor)
	if err != nil {
		return fmt.Errorf("[provision] check prior data migrations: %w", err)
	}
	if len(blockers) > 0 {
		return dataMigrationRefusal(
			"[provision] required data migrations are incomplete on the preserved database(s) — refusing to deploy applications ahead of them:",
			"[provision] cannot verify required data migrations on the preserved database(s) — refusing to deploy applications until their state can be read:",
			blockers)
	}
	fmt.Fprintf(out, "[provision] required data migrations verified for %s (folded/out-of-window migrations skipped).\n", targetVersion)
	return nil
}

// provisionDataMigrationBlockers returns the catalog's required data migrations up to targetVersion that block deploying
// applications, judged from the per-service database state stateFor reads. The pre-deploy release WINDOW is applied
// BEFORE any database I/O: datamigrate.PreDeployBlockers excludes target-line and not-yet-due requirements and only
// invokes the state source for those that can actually block this deployment, so a migration irrelevant to this deploy
// never triggers a baseline/ledger read that could abort provisioning if its DB is down.
func provisionDataMigrationBlockers(ctx context.Context, catalog []releases.Release, targetVersion string, meteringSources []string, stateFor func(service string) (dbMigrationState, error)) ([]datamigrate.Blocker, error) {
	reqs := preflight.CatalogRequirements(catalog, targetVersion)
	introduced := make(map[string]string, len(reqs))
	for _, r := range reqs {
		introduced[dataMigrationKey(r.Service, r.ID)] = r.IntroducedIn
	}
	src := provisionDataMigrationStateSource(introduced, dataMigrationStateIDs(catalog, meteringSources), stateFor)
	return datamigrate.PreDeployBlockers(ctx, src, reqs, targetVersion, releases.CompareSemver, releases.BaseVersion)
}

// readCreatedReleasesFn reads the release that created each physical database of a logical database.
var readCreatedReleasesFn = func(ctx context.Context, rc *resolvedCluster, sshPool *ssh.Pool, dbName string) (map[string]string, error) {
	return readProvisionBaselineValues(ctx, rc, sshPool, rc.Manifest, dbName, provisioner.ReadPostgresBaselineCreatedReleases)
}

// runCreatedDatabaseDataMigrations runs, through the deployed service binaries, every required data migration up to
// targetVersion that the pre-deploy gate let through because each owning database was created at or after the
// migration's release. Such a migration finds no rows to convert, so it needs no backup gate; running it records
// completion in the service's own ledger, which the postdeploy gate and later release applies read. A migration on a
// database without that record is left to the operator, as `release apply` leaves the target's own migrations.
func runCreatedDatabaseDataMigrations(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, targetVersion string) error {
	catalog, err := loadReleaseCatalog()
	if err != nil {
		return fmt.Errorf("[provision] embedded release catalog failed to load: %w", err)
	}
	reqs := preflight.CatalogRequirements(catalog, targetVersion)
	if len(reqs) == 0 {
		return nil
	}
	src := priorDataMigrationSourceFn(sshPool, rc.Manifest)
	createdByDB := map[string]map[string]string{}
	var runs []priorDataMigration
	for _, r := range reqs {
		dbName, ok := releases.ServiceDatabaseLookup(r.Service)
		if !ok {
			continue
		}
		created, cached := createdByDB[dbName]
		if !cached {
			created, err = readCreatedReleasesFn(ctx, rc, sshPool, dbName)
			if err != nil {
				return fmt.Errorf("[provision] read the release that created %s: %w", dbName, err)
			}
			createdByDB[dbName] = created
		}
		if !createdAtOrAfterAll(r.IntroducedIn, created) {
			continue
		}
		live := src(ctx, r.Service, r.ID)
		switch {
		case live.FetchError != nil:
			return fmt.Errorf("[provision] read data migration %s.%s: %w", r.Service, r.ID, live.FetchError)
		case live.NotAdopted || live.NotRegistered:
			return fmt.Errorf("[provision] data migration %s.%s cannot run on the deployed %s binary (not registered or not adopted)", r.Service, r.ID, r.Service)
		case live.Status == datamigrate.StatusCompleted:
		case live.Status == datamigrate.StatusPending || live.Status == datamigrate.StatusFailed:
			runs = append(runs, priorDataMigration{release: releases.BaseVersion(r.IntroducedIn), service: r.Service, id: r.ID, status: live.Status})
		default:
			return fmt.Errorf("[provision] data migration %s.%s is %s on a database created at or after its release; check it with `frameworks cluster data-migrate status %s.%s`", r.Service, r.ID, live.Status, r.Service, r.ID)
		}
	}
	if len(runs) == 0 {
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "[provision] running %d required data migration(s) on databases created at or after their release (nothing to convert; records completion):\n", len(runs))
	return runPriorDataMigrations(ctx, cmd, rc, sshPool, runs, false)
}

// plannedMeteringSources returns the distinct METERING_SOURCE_ID values the plan's periscope-metering tasks deploy with,
// rendered as the deploy renders them.
func plannedMeteringSources(plan *orchestrator.ExecutionPlan, render requiredEnvConfigRenderer) ([]string, error) {
	if plan == nil {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var sources []string
	for _, task := range plan.AllTasks {
		if task == nil || task.ServiceID != "periscope-metering" {
			continue
		}
		env, err := render(task)
		if err != nil {
			return nil, fmt.Errorf("render %s config for its metering source: %w", task.Name, err)
		}
		source := strings.TrimSpace(env["METERING_SOURCE_ID"])
		if source == "" {
			return nil, fmt.Errorf("%s on %s has no METERING_SOURCE_ID; cannot check the data migrations it keeps per metering source", task.Name, task.Host)
		}
		if _, dup := seen[source]; !dup {
			seen[source] = struct{}{}
			sources = append(sources, source)
		}
	}
	sort.Strings(sources)
	return sources, nil
}

// dataMigrationKey is the stable lookup key for a (service, id) requirement (NUL-separated so neither field can spoof a
// boundary).
func dataMigrationKey(service, id string) string { return service + "\x00" + id }

// foldedBelowAllFloors reports whether introducedIn is STRICTLY BELOW the baseline floor of every owning physical
// database (all non-empty) — the canonical fold rule: a migration strictly below the floor a database was born at is
// folded into that baseline. It is NOT universally folded (and must still be checked against the ledger) when there is
// no owning database, any owning database has no marker ("" — an existing pre-baseline cluster), or introducedIn is not
// strictly below one of the owning floors.
func foldedBelowAllFloors(introducedIn string, floors map[string]string) bool {
	if len(floors) == 0 {
		return false
	}
	for _, floor := range floors {
		if floor == "" || releases.CompareSemver(introducedIn, floor) >= 0 {
			return false
		}
	}
	return true
}

// createdAtOrAfterAll reports whether every owning database records a release that created it at or after introducedIn
// (compared by base version). No code older than that release wrote such a database's rows, so the migration has
// nothing to convert on it. A database without a recorded release ("") keeps the migration checked against the ledger.
func createdAtOrAfterAll(introducedIn string, created map[string]string) bool {
	if len(created) == 0 {
		return false
	}
	introducedBase := releases.BaseVersion(introducedIn)
	for _, release := range created {
		if release == "" || releases.CompareSemver(releases.BaseVersion(release), introducedBase) < 0 {
			return false
		}
	}
	return true
}

// dataMigrationStateIDs maps each catalog data migration the services key per metering source to the ledger ids it
// must have completed: <id>@<source> for each planned source, none when no periscope-metering deploy is planned (no
// runner, and no metered dataset, exists for it). Migrations absent from the map are recorded under their plain id.
func dataMigrationStateIDs(catalog []releases.Release, meteringSources []string) map[string][]string {
	out := map[string][]string{}
	for _, rel := range catalog {
		for _, dm := range rel.RequiredDataMigrations {
			if dm.StateNamespace != releases.StateNamespaceMeteringSource {
				continue
			}
			ids := make([]string, 0, len(meteringSources))
			for _, source := range meteringSources {
				ids = append(ids, dm.ID+"@"+source)
			}
			out[dataMigrationKey(dm.Service, dm.ID)] = ids
		}
	}
	return out
}

// provisionDataMigrationStateSource builds a datamigrate.StateSource that reads per-service database state LAZILY (via
// stateFor) and derives a LiveStatus with dataMigrationLiveStatus. PreDeployBlockers invokes it only for in-window
// requirements, so stateFor — and its database I/O — never runs for a migration excluded by the release window.
func provisionDataMigrationStateSource(introduced map[string]string, stateIDs map[string][]string, stateFor func(service string) (dbMigrationState, error)) datamigrate.StateSource {
	return func(_ context.Context, service, id string) datamigrate.LiveStatus {
		s, err := stateFor(service)
		if err != nil {
			return datamigrate.LiveStatus{ID: id, Service: service, FetchError: err}
		}
		key := dataMigrationKey(service, id)
		ids, keyed := stateIDs[key]
		if !keyed {
			ids = []string{id}
		}
		return dataMigrationLiveStatus(service, id, introduced[key], ids, s)
	}
}

// dataMigrationLiveStatus classifies one in-window requirement against durable evidence: an unresolvable owning database
// is a FetchError (fail closed); a migration STRICTLY BELOW the owning databases' baseline floor(s) is folded into the
// baseline they were born from, and one introduced at or before the release that created every owning database has
// nothing to convert, so both report StatusCompleted; otherwise each of its ledger ids (stateIDs) must be
// StatusCompleted in the `_data_migrations` ledger of every owning database, else its live status (which classify()
// blocks on) is returned.
func dataMigrationLiveStatus(service, id, introducedIn string, stateIDs []string, s dbMigrationState) datamigrate.LiveStatus {
	live := datamigrate.LiveStatus{ID: id, Service: service}
	if !s.hasDB {
		live.FetchError = fmt.Errorf("service %q owns no database in the catalog; cannot verify data-migration %q", service, id)
		return live
	}
	if foldedBelowAllFloors(introducedIn, s.floors) {
		live.Status = datamigrate.StatusCompleted // folded into the baseline the database was born from
		return live
	}
	if createdAtOrAfterAll(introducedIn, s.created) {
		live.Status = datamigrate.StatusCompleted // no code older than the migration wrote these databases' rows
		return live
	}
	for _, led := range s.ledgers {
		for _, stateID := range stateIDs {
			if led.Statuses[stateID] != string(datamigrate.StatusCompleted) {
				live.Status = datamigrate.Status(led.Statuses[stateID]) // "" or a non-completed status → classify() blocks
				return live
			}
		}
	}
	live.Status = datamigrate.StatusCompleted
	return live
}

// readProvisionDataMigrationLedgers reads the _data_migrations completion state for a service's owning database over
// SSH, resolving the physical database(s) the same way the upgrade schema gate does (schemaDatabasesFromConfigs /
// yugabyteSchemaDatabases), so Yugabyte regional aliases map to the same ledger the gate checks.
func readProvisionDataMigrationLedgers(ctx context.Context, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, dbName string) (map[string]provisioner.DataMigrationLedger, error) {
	if hasUnscopedDatabaseDeployments(manifest) {
		all := map[string]provisioner.DataMigrationLedger{}
		err := forEachDatabaseDeployment(manifest, func(view *inventory.Manifest) error {
			if !deploymentOwnsLogicalDatabase(view, dbName) {
				return nil
			}
			items, err := readProvisionDataMigrationLedgers(ctx, rc.withDatabaseManifest(view), sshPool, view, dbName)
			for key, value := range items {
				all[view.DatabaseDeployment+"/"+key] = value
			}
			return err
		})
		return all, err
	}

	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled {
		return nil, fmt.Errorf("a data migration is declared but postgres is not enabled in the manifest; cannot verify its state")
	}
	dbHost, ok := resolvePGHost(manifest, pg)
	if !ok {
		return nil, fmt.Errorf("cannot resolve postgres host from manifest")
	}
	password, _ := resolveYugabytePassword(pg, sharedEnvForGate(rc)) //nolint:errcheck // a missing yugabyte password surfaces as a read error below
	return provisioner.ReadDataMigrationLedgers(ctx, sshPool, dbHost, pg, password, provisionOwningDatabases(manifest, pg, dbName))
}

// provisionBaselineReader reads one `_schema_baseline` value per physical database on a PostgreSQL/Yugabyte server.
type provisionBaselineReader func(ctx context.Context, sshPool *ssh.Pool, host inventory.Host, pg *inventory.PostgresConfig, databases []provisioner.SchemaDatabase) (map[string]string, error)

// readProvisionBaselineValues reads a `_schema_baseline` value (floor or created release) of a service's owning
// database(s), resolving the physical database(s) exactly as the ledger read does so they key off the same names.
func readProvisionBaselineValues(ctx context.Context, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, dbName string, read provisionBaselineReader) (map[string]string, error) {
	if hasUnscopedDatabaseDeployments(manifest) {
		all := map[string]string{}
		err := forEachDatabaseDeployment(manifest, func(view *inventory.Manifest) error {
			if !deploymentOwnsLogicalDatabase(view, dbName) {
				return nil
			}
			items, err := readProvisionBaselineValues(ctx, rc.withDatabaseManifest(view), sshPool, view, dbName, read)
			for key, value := range items {
				all[view.DatabaseDeployment+"/"+key] = value
			}
			return err
		})
		return all, err
	}

	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled {
		return nil, fmt.Errorf("a data migration is declared but postgres is not enabled in the manifest; cannot read its baseline provenance")
	}
	dbHost, ok := resolvePGHost(manifest, pg)
	if !ok {
		return nil, fmt.Errorf("cannot resolve postgres host from manifest")
	}
	return read(ctx, sshPool, dbHost, pg, provisionOwningDatabases(manifest, pg, dbName))
}

// provisionOwningDatabases resolves the physical schema database(s) for a logical database name, matching the upgrade
// gate's mapping (Yugabyte regional aliases included).
func provisionOwningDatabases(manifest *inventory.Manifest, pg *inventory.PostgresConfig, dbName string) []provisioner.SchemaDatabase {
	return yugabyteSchemaDatabases([]inventory.DatabaseConfig{{Name: dbName}}, manifest)
}
