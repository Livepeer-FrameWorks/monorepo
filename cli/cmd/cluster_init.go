package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/watchdog"

	"github.com/spf13/cobra"
)

// newClusterInitCmd creates the init command
func newClusterInitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init [service]",
		Short: "Initialize databases, topics, and tables",
		Long: `Initialize data structures for infrastructure services:

Available Services:
  postgres    - Create databases/schemas for PostgreSQL
  yugabyte    - Create databases/schemas for YugabyteDB
  kafka       - Create topics with correct partitions/replication
  clickhouse  - Create databases and tables
  all         - Initialize all services (default)

Initialization is idempotent - safe to run multiple times.
Existing databases/topics/tables will be skipped.`,
		Example: `  frameworks cluster init yugabyte
  frameworks cluster init postgres
  frameworks cluster init kafka
  frameworks cluster init all`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			service := "all"
			if len(args) > 0 {
				service = args[0]
			}

			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if err := requirePlatformIfImplicitManifest(rc, cmd.OutOrStdout()); err != nil {
				return err
			}
			return runInit(cmd, rc, service)
		},
	}

	return cmd
}

// initStallWindow bounds silence in `cluster init`: every init role output line is progress.
const initStallWindow = 10 * time.Minute

// runInit executes the init command against an already-loaded manifest.
func runInit(cmd *cobra.Command, rc *resolvedCluster, service string) (err error) {
	out := cmd.OutOrStdout()
	ux.Heading(out, fmt.Sprintf("Initializing %s from manifest: %s", service, rc.ManifestPath))

	ctx, progress := watchdog.Start(context.Background(), "init "+service, initStallWindow)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()

	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := ssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	switch service {
	case "postgres", "yugabyte", "database", "all":
		if err := initPostgres(ctx, cmd, rc, sshPool); err != nil {
			return fmt.Errorf("failed to initialize database backend: %w", err)
		}
	}

	switch service {
	case "kafka", "all":
		if err := initKafka(ctx, cmd, rc, sshPool); err != nil {
			return fmt.Errorf("failed to initialize kafka: %w", err)
		}
	}

	switch service {
	case "clickhouse", "all":
		if err := initClickHouse(ctx, cmd, rc, sshPool); err != nil {
			return fmt.Errorf("failed to initialize clickhouse: %w", err)
		}
	}

	ux.Success(out, "Initialization complete")
	ux.PrintNextSteps(out, []ux.NextStep{
		{Cmd: "frameworks cluster seed", Why: "Load SQL-owned seed data when configured."},
		{Cmd: "frameworks cluster doctor", Why: "Verify the cluster is ready."},
	})
	return nil
}

// initPostgres initializes Postgres databases
func initPostgres(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, pool *ssh.Pool) error {
	if hasUnscopedDatabaseDeployments(rc.Manifest) {
		return forEachDatabaseDeployment(rc.Manifest, func(view *inventory.Manifest) error {
			return initPostgres(ctx, cmd, rc.withDatabaseManifest(view), pool)
		})
	}
	manifest := rc.Manifest
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled {
		fmt.Fprintln(cmd.OutOrStdout(), "Postgres not enabled, skipping...")
		return nil
	}

	// Resolve host — YugabyteDB uses first node, vanilla PG uses Host
	var host inventory.Host
	var ok bool
	if pg.IsYugabyte() && len(pg.Nodes) > 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Initializing YugabyteDB databases...")
		host, ok = manifest.GetHost(pg.Nodes[0].Host)
		if !ok {
			return fmt.Errorf("yugabyte node host %s not found", pg.Nodes[0].Host)
		}
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Initializing Postgres databases...")
		host, ok = manifest.GetHost(pg.Host)
		if !ok {
			return fmt.Errorf("postgres host %s not found", pg.Host)
		}
	}

	init, err := postgresInitConfig(rc, nil)
	if err != nil {
		return err
	}
	prov, provErr := provisioner.GetProvisioner(init.service, pool)
	if provErr != nil {
		return provErr
	}
	if initErr := initializeOutsideRelayout(ctx, pool, host, pg, func() error { return prov.Initialize(ctx, host, init.config) }); initErr != nil {
		return initErr
	}

	// Expand migrations need the target. Without them it only names the release
	// a new database records as its creator, so an unresolvable channel then
	// records none instead of failing init.
	hasMigrations, hasErr := provisioner.HasMigrationsForDatabases(init.schemaDatabases, "expand")
	if hasErr != nil {
		return hasErr
	}
	resolved, targetErr := resolveMigrationTarget(rc, "")
	if targetErr != nil {
		if hasMigrations {
			return fmt.Errorf("resolve init target version: %w", targetErr)
		}
		resolved = ""
	}
	target := ""
	if hasMigrations {
		target = resolved
	}
	return applyPostgresSchemasAndMigrations(ctx, cmd.OutOrStdout(), init.service, host, init.config, prov, init.schemaDatabases, target, resolved, pool, pg, init.password)
}

// postgresRoleInit is the configuration the postgres or yugabyte role's init
// and schema tags receive for a set of manifest databases.
type postgresRoleInit struct {
	service         string
	config          provisioner.ServiceConfig
	schemaDatabases []provisioner.SchemaDatabase
	password        string
}

// postgresInitConfig builds the owner/runtime role metadata, credentials, and
// baseline schema targets for the manifest's databases, the same inputs
// `cluster init`, provisioning, and the release database bootstrap hand to the
// role. When only is non-nil it restricts both lists to those physical database
// names (Yugabyte regional aliases included).
func postgresInitConfig(rc *resolvedCluster, only map[string]struct{}) (postgresRoleInit, error) {
	manifest := rc.Manifest
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled {
		return postgresRoleInit{}, fmt.Errorf("postgres is not enabled in the manifest")
	}
	// Local administration may use peer/trust authentication, but the roles
	// created here always need their distinct owner and runtime credentials.
	sharedEnv, err := rc.SharedEnv()
	if err != nil {
		return postgresRoleInit{}, fmt.Errorf("load manifest env_files: %w", err)
	}
	clusterEnvs, clusterEnvErr := rc.ClusterEnvs()
	if clusterEnvErr != nil {
		return postgresRoleInit{}, fmt.Errorf("load cluster env_files: %w", clusterEnvErr)
	}
	password, err := resolveYugabytePassword(pg, sharedEnv)
	if err != nil {
		return postgresRoleInit{}, err
	}
	if !pg.IsYugabyte() {
		password = strings.TrimSpace(sharedEnv["DATABASE_PASSWORD"])
		if password == "" {
			return postgresRoleInit{}, fmt.Errorf("DATABASE_PASSWORD missing from manifest env_files — add it to your gitops secrets")
		}
	}
	runtimePassword := strings.TrimSpace(sharedEnv["DATABASE_RUNTIME_PASSWORD"])
	if runtimePassword == "" {
		return postgresRoleInit{}, fmt.Errorf("DATABASE_RUNTIME_PASSWORD missing from manifest env_files — add it to your gitops secrets")
	}

	included := func(name string) bool {
		if only == nil {
			return true
		}
		_, ok := only[strings.TrimSpace(name)]
		return ok
	}
	var dbConfigs []inventory.DatabaseConfig
	source := expandedYugabyteDatabaseConfigs(pg.Databases, manifest)
	for _, db := range source {
		if included(db.Name) {
			dbConfigs = append(dbConfigs, db)
		}
	}
	databases := yugabyteDatabaseConfigsToMetadata(dbConfigs, manifest, sharedEnv, clusterEnvs, password)

	config := provisioner.ServiceConfig{
		Version: pg.Version,
		Port:    pg.EffectivePort(),
		Metadata: map[string]any{
			"platform_channel": manifest.ResolvedChannel(),
			"databases":        databases,
		},
	}

	// The role's init tag uses community.postgresql over the network;
	// password is propagated as a role var via the registry-provided
	// provisioner, which reads postgres_password from metadata.
	config.Metadata["postgres_password"] = password
	config.Metadata["postgres_runtime_password"] = runtimePassword

	service := "postgres"
	if pg.IsYugabyte() {
		service = "yugabyte"
	}
	if err := validateInfrastructureRuntimeRoleConfig(service, config); err != nil {
		return postgresRoleInit{}, err
	}

	allSchemaDatabases := yugabyteSchemaDatabases(pg.Databases, manifest)
	schemaDatabases := make([]provisioner.SchemaDatabase, 0, len(allSchemaDatabases))
	for _, database := range allSchemaDatabases {
		if included(database.Name) {
			schemaDatabases = append(schemaDatabases, database)
		}
	}
	return postgresRoleInit{service: service, config: config, schemaDatabases: schemaDatabases, password: password}, nil
}

// applyPostgresBaselineSchemas runs the role's schema tag for the databases that
// have an embedded baseline. The role applies a baseline only to a service
// schema without base tables and then grants owner and runtime privileges.
// Yugabyte baselines carry each source database's declared layout. A database the
// role creates from the baseline records createdRelease ("" records none).
func applyPostgresBaselineSchemas(
	ctx context.Context,
	out io.Writer,
	service string,
	host inventory.Host,
	config provisioner.ServiceConfig,
	prov provisioner.Provisioner,
	databases []provisioner.SchemaDatabase,
	createdRelease string,
) error {
	engine := provisioner.SQLEnginePostgres
	if service == "yugabyte" {
		engine = provisioner.SQLEngineYugabyte
	}
	if createdRelease != "" {
		databases = slices.Clone(databases)
		for i := range databases {
			databases[i].CreatedRelease = createdRelease
		}
	}
	schemaItems, schemaCleanup, err := provisioner.BuildSchemaItemsForEngine(databases, engine)
	defer schemaCleanup()
	if err != nil {
		return fmt.Errorf("collect baseline schemas: %w", err)
	}
	if len(schemaItems) == 0 {
		return nil
	}
	applier, ok := prov.(provisioner.SchemaApplier)
	if !ok {
		return fmt.Errorf("%s provisioner does not implement SchemaApplier", service)
	}
	cfg := configWithMetadata(config)
	schemaKey := "postgres_schema_items"
	if service == "yugabyte" {
		schemaKey = "yugabyte_schema_items"
	}
	cfg.Metadata[schemaKey] = schemaItems
	fmt.Fprintf(out, "Applying %s baseline schemas...\n", service)
	if applyErr := applier.ApplySchemas(ctx, host, cfg); applyErr != nil {
		return fmt.Errorf("apply %s baseline schemas: %w", service, applyErr)
	}
	ux.Success(out, fmt.Sprintf("%s baseline schemas applied", service))
	return nil
}

func applyPostgresSchemasAndMigrations(
	ctx context.Context,
	out io.Writer,
	service string,
	host inventory.Host,
	config provisioner.ServiceConfig,
	prov provisioner.Provisioner,
	databases []provisioner.SchemaDatabase,
	targetVersion string,
	createdRelease string,
	sshPool *ssh.Pool,
	pg *inventory.PostgresConfig,
	password string,
) error {
	engine := provisioner.SQLEnginePostgres
	if service == "yugabyte" {
		engine = provisioner.SQLEngineYugabyte
	}
	if err := applyPostgresBaselineSchemas(ctx, out, service, host, config, prov, databases, createdRelease); err != nil {
		return err
	}

	if targetVersion == "" {
		hasMigrations, hasErr := provisioner.HasMigrationsForDatabases(databases, "expand")
		if hasErr != nil {
			return hasErr
		}
		if !hasMigrations {
			return nil
		}
		return fmt.Errorf("target version required when embedded expand migrations exist")
	}
	// Baseline-floor guard: the baseline schema just established the durable _schema_baseline marker, so now — before
	// applying any post-floor expand migration — refuse if this database is missing a below-floor migration that was
	// folded into the baseline (it would otherwise be silently skipped and the expand migrations would build on an
	// incomplete schema). This is the same guard `cluster migrate` runs; provisioning applies baseline+expand directly,
	// so without it a preserved database missing a folded ledger entry would be silently stranded. Read-only; fail-closed.
	// The engine label is always "postgres" (the postgres family, incl. Yugabyte) to match the guard's refusal message.
	//
	// MANDATORY here: this point is reached only when expand migrations WILL be applied (targetVersion != ""). A nil ssh
	// pool or postgres config cannot verify the floor, and silently skipping would defeat the guard — so refuse rather
	// than apply expand unverified. (Callers doing a schema-only apply pass no target and return above, never reaching
	// here.) ClickHouse's equivalent guard is likewise unconditional.
	if sshPool == nil || pg == nil {
		return fmt.Errorf("apply %s expand migrations: baseline-floor guard requires a database connection (ssh pool and postgres config), but one was nil; refusing to apply expand without verifying the floor", service)
	}
	if gap, gErr := provisioner.PostgresBelowFloorGap(ctx, sshPool, host, pg, password, databases); gErr != nil {
		return fmt.Errorf("baseline-floor check (%s): %w", service, gErr)
	} else if len(gap) > 0 {
		return fmt.Errorf("%s", provisioner.FormatBelowFloorRefusal("postgres", gap))
	}

	fmt.Fprintf(out, "Applying %s expand migrations up to %s...\n", service, targetVersion)
	migrationItems, err := provisioner.BuildMigrationItemsForEngine(databases, "expand", targetVersion, engine)
	if err != nil {
		return fmt.Errorf("collect migrations: %w", err)
	}
	if len(migrationItems) == 0 {
		return nil
	}
	migrator, ok := prov.(provisioner.Migrator)
	if !ok {
		return fmt.Errorf("%s provisioner does not implement Migrator", service)
	}
	cfg := configWithMetadata(config)
	migrateKey := "postgres_migrate_items"
	if service == "yugabyte" {
		migrateKey = "yugabyte_migrate_items"
	}
	cfg.Metadata[migrateKey] = migrationItems
	fmt.Fprintf(out, "Applying %s migrations...\n", service)
	if err := migrator.ApplyMigrations(ctx, host, cfg, false); err != nil {
		return fmt.Errorf("apply %s migrations: %w", service, err)
	}
	ux.Success(out, fmt.Sprintf("%s migrations applied", service))
	return nil
}

func configWithMetadata(config provisioner.ServiceConfig) provisioner.ServiceConfig {
	metadata := make(map[string]any, len(config.Metadata)+1)
	maps.Copy(metadata, config.Metadata)
	config.Metadata = metadata
	return config
}

// initKafka initializes Kafka topics
func initKafka(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, pool *ssh.Pool) error {
	manifest := rc.Manifest
	if manifest.Infrastructure.Kafka == nil || !manifest.Infrastructure.Kafka.Enabled {
		fmt.Fprintln(cmd.OutOrStdout(), "Kafka not enabled, skipping...")
		return nil
	}

	fmt.Fprintln(cmd.OutOrStdout(), "Initializing Kafka topics...")

	// Get first broker host
	if len(manifest.Infrastructure.Kafka.Brokers) == 0 {
		return fmt.Errorf("no kafka brokers configured")
	}

	broker := manifest.Infrastructure.Kafka.Brokers[0]
	host, ok := manifest.GetHost(broker.Host)
	if !ok {
		return fmt.Errorf("kafka broker host %s not found", broker.Host)
	}

	prov, err := provisioner.GetProvisioner("kafka", pool)
	if err != nil {
		return err
	}

	topicsConfig := []map[string]any{}
	for _, topic := range manifest.Infrastructure.Kafka.Topics {
		topicCfg := map[string]any{
			"name":               topic.Name,
			"partitions":         topic.Partitions,
			"replication_factor": topic.ReplicationFactor,
		}
		if len(topic.Config) > 0 {
			topicCfg["config"] = topic.Config
		}
		topicsConfig = append(topicsConfig, topicCfg)
	}

	config := provisioner.ServiceConfig{
		Port: broker.Port,
		Metadata: map[string]any{
			"platform_channel": manifest.ResolvedChannel(),
			"topics":           topicsConfig,
		},
	}
	rc.applyReleaseMetadata(config.Metadata)

	return prov.Initialize(ctx, host, config)
}

// initClickHouse initializes ClickHouse databases, applies the embedded
// baseline schema, and runs any embedded migrations up to the cluster's
// resolved channel version. Reconciliation parallels initPostgres: schema
// (idempotent IF NOT EXISTS DDL) followed by versioned migrations whose role
// task records ledger rows. No blind ledger pre-seed — every migration is
// applied through migrate.yml so the ledger only ever reflects executed SQL.
func initClickHouse(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, pool *ssh.Pool) error {
	manifest := rc.Manifest
	out := cmd.OutOrStdout()
	if manifest.Infrastructure.ClickHouse == nil || !manifest.Infrastructure.ClickHouse.Enabled {
		fmt.Fprintln(out, "ClickHouse not enabled, skipping...")
		return nil
	}

	fmt.Fprintln(out, "Initializing ClickHouse databases and tables...")

	ch := manifest.Infrastructure.ClickHouse
	// Bootstrap currently targets a single ClickHouse node. A larger manifest would
	// require ordered Keeper quorum formation before Replicated DB creation, so refuse
	// it before any partial initialization.
	if ch.IsMultiNode() {
		return fmt.Errorf("multi-node ClickHouse bootstrap (%d nodes) is unsupported; declare exactly one node", len(ch.Nodes))
	}
	prov, err := provisioner.GetProvisioner("clickhouse", pool)
	if err != nil {
		return err
	}

	// Load the manifest's shared env once — both schema apply and migration
	// apply reach the server via clickhouse-client and need the password.
	chEnv, envErr := rc.SharedEnv()
	if envErr != nil {
		return fmt.Errorf("load manifest env_files: %w", envErr)
	}
	chPassword := chEnv["CLICKHOUSE_PASSWORD"]

	// Shared Replicated-cluster metadata. keeper_nodes being non-empty is what
	// makes init.yml create `periscope` with the Replicated database engine
	// (so its tables replicate and refreshable MVs coordinate); the {shard}/
	// {replica} macros themselves come from each node's cluster.xml.
	clusterMeta := func(replica string, nodeID int) map[string]any {
		md := map[string]any{
			"platform_channel":    manifest.ResolvedChannel(),
			"databases":           ch.Databases,
			"clickhouse_password": chPassword,
		}
		maps.Copy(md, clickhouseClusterMetadata(manifest, ch, replica, nodeID, chEnv))
		rc.applyReleaseMetadata(md)
		return md
	}

	// Database creation runs on EVERY node so each joins the Replicated database's
	// replica group (the DDL log lives per-replica in Keeper; a node that hasn't
	// created the DB isn't a member). Table DDL + migrations then run once on the
	// coordinator below and propagate to joined replicas via the Keeper DDL log.
	for _, node := range ch.Nodes {
		nodeHost, hostOK := manifest.GetHost(node.Host)
		if !hostOK {
			return fmt.Errorf("clickhouse node host %s not found", node.Host)
		}
		nodeCfg := provisioner.ServiceConfig{Port: ch.Port, Metadata: clusterMeta(node.Host, node.ID)}
		if initErr := prov.Initialize(ctx, nodeHost, nodeCfg); initErr != nil {
			return initErr
		}
	}

	if len(ch.Databases) == 0 {
		return nil
	}

	// Coordinator (lowest node ID) owns table DDL + migrations.
	host, ok := manifest.GetHost(ch.CoordinatorHost())
	if !ok {
		return fmt.Errorf("clickhouse coordinator host %s not found", ch.CoordinatorHost())
	}
	config := provisioner.ServiceConfig{Port: ch.Port, Metadata: clusterMeta(ch.CoordinatorHost(), 0)}

	if len(ch.Databases) == 0 {
		return nil
	}

	schemaItems, schemaErr := provisioner.BuildClickHouseSchemaItems(ch.Databases)
	if schemaErr != nil {
		return fmt.Errorf("collect clickhouse baseline schemas: %w", schemaErr)
	}
	if len(schemaItems) > 0 {
		applier, applierOK := prov.(provisioner.SchemaApplier)
		if !applierOK {
			return fmt.Errorf("clickhouse provisioner does not implement SchemaApplier")
		}
		schemaCfg := configWithMetadata(config)
		schemaCfg.Metadata["clickhouse_schema_items"] = schemaItems
		fmt.Fprintln(out, "Applying ClickHouse baseline schemas...")
		if err := applier.ApplySchemas(ctx, host, schemaCfg); err != nil {
			return fmt.Errorf("apply clickhouse baseline schemas: %w", err)
		}
		ux.Success(out, "ClickHouse baseline schemas applied")
	}

	hasMigrations, hasErr := provisioner.HasClickHouseMigrations(ch.Databases, "expand")
	if hasErr != nil {
		return hasErr
	}
	if !hasMigrations {
		return nil
	}

	// Baseline-floor guard (see applyPostgresSchemasAndMigrations): the baseline schema established the durable marker,
	// so refuse before applying post-floor expand migrations if this database is missing a folded below-floor migration.
	// Provisioning applies ClickHouse baseline+expand directly, so without this a preserved analytics store missing a
	// folded ledger entry would be silently stranded. Read-only; fail-closed.
	if gap, gErr := provisioner.ClickHouseBelowFloorGap(ctx, pool, host, ch.EffectivePort(), chPassword, ch.Databases); gErr != nil {
		return fmt.Errorf("baseline-floor check (clickhouse): %w", gErr)
	} else if len(gap) > 0 {
		return fmt.Errorf("%s", provisioner.FormatBelowFloorRefusal("clickhouse", gap))
	}

	target, targetErr := resolveMigrationTarget(rc, "")
	if targetErr != nil {
		return fmt.Errorf("resolve init target version: %w", targetErr)
	}
	migrationItems, miErr := provisioner.BuildClickHouseMigrationItems(ch.Databases, "expand", target)
	if miErr != nil {
		return fmt.Errorf("collect clickhouse migrations: %w", miErr)
	}
	if len(migrationItems) == 0 {
		return nil
	}
	migrator, ok := prov.(provisioner.Migrator)
	if !ok {
		return fmt.Errorf("clickhouse provisioner does not implement Migrator")
	}
	migCfg := configWithMetadata(config)
	migCfg.Metadata["clickhouse_migrate_items"] = migrationItems
	fmt.Fprintf(out, "Applying ClickHouse expand migrations up to %s...\n", target)
	if err := migrator.ApplyMigrations(ctx, host, migCfg, false); err != nil {
		return fmt.Errorf("apply clickhouse migrations: %w", err)
	}
	ux.Success(out, "ClickHouse migrations applied")
	return nil
}
