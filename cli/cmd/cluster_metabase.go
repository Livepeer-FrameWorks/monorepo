package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/metabase"

	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	mbspecs "github.com/Livepeer-FrameWorks/monorepo/pkg/metabase"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"

	"github.com/spf13/cobra"
)

func newClusterMetabaseCmd() *cobra.Command {
	var opts metabase.SyncOptions

	cmd := &cobra.Command{
		Use:   "metabase",
		Short: "Manage cluster Metabase content",
	}
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync managed Metabase cards without overwriting manual edits",
		Long: `Sync the FrameWorks-managed Metabase card specs.

Without --file, every embedded spec is synced to the dashboard it declares
(collections and dashboards are created when missing). The ClickHouse
database connection is converged onto the manifest first: host, port, user
frameworks_analytics, database and the CLICKHOUSE_ANALYTICS_PASSWORD from the
manifest env_files; every other connection setting is kept. The Metabase URL
is derived from the cluster manifest's root_domain and the API key is read
from the manifest env_files (METABASE_API_KEY); flags and environment
variables override both.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.BaseURL = firstNonEmpty(opts.BaseURL, os.Getenv("METABASE_URL"))
			opts.SessionID = firstNonEmpty(opts.SessionID, os.Getenv("METABASE_SESSION_ID"))
			opts.APIKey = firstNonEmpty(opts.APIKey, os.Getenv("METABASE_API_KEY"))
			if opts.Dashboard != "" && opts.SpecPath == "" {
				return errors.New("--dashboard overrides a single spec's target; combine it with --file")
			}
			clickHouse, err := fillMetabaseFromManifest(cmd, &opts)
			if err != nil {
				return err
			}
			opts.Out = cmd.OutOrStdout()
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()

			specs, err := metabaseSpecSources(opts.SpecPath)
			if err != nil {
				return err
			}
			if clickHouse != nil {
				access := metabase.Access{BaseURL: opts.BaseURL, SessionID: opts.SessionID, APIKey: opts.APIKey}
				id, err := metabase.EnsureClickHouseDatabase(ctx, access, opts.Database, opts.DatabaseID, *clickHouse, opts.DryRun, cmd.OutOrStdout())
				if err != nil {
					return fmt.Errorf("converge Metabase database %q: %w", opts.Database, err)
				}
				if id == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "Cards sync once the database exists.")
					return nil
				}
				opts.DatabaseID = id
			}
			var total metabase.SyncSummary
			for _, src := range specs {
				runOpts := opts
				runOpts.SpecPath = src.path
				runOpts.SpecContent = src.content
				fmt.Fprintf(cmd.OutOrStdout(), "Syncing %s...\n", src.name)
				summary, err := metabase.Sync(ctx, runOpts)
				if err != nil {
					return fmt.Errorf("sync %s: %w", src.name, err)
				}
				total.Created += summary.Created
				total.Updated += summary.Updated
				total.Adopted += summary.Adopted
				total.Unchanged += summary.Unchanged
				total.AddedToDashboard += summary.AddedToDashboard
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Metabase sync complete: %d created, %d updated, %d adopted, %d unchanged, %d added to dashboard\n",
				total.Created, total.Updated, total.Adopted, total.Unchanged, total.AddedToDashboard)
			return nil
		},
	}
	syncCmd.Flags().StringVar(&opts.BaseURL, "url", "", "Metabase base URL (default: $METABASE_URL, else derived from the manifest root_domain)")
	syncCmd.Flags().StringVar(&opts.SessionID, "session-id", "", "Metabase session id (default: $METABASE_SESSION_ID)")
	syncCmd.Flags().StringVar(&opts.APIKey, "api-key", "", "Metabase API key (default: $METABASE_API_KEY, else METABASE_API_KEY from the manifest env_files)")
	syncCmd.Flags().StringVar(&opts.SpecPath, "file", "", "sync a single card spec file instead of the embedded specs")
	syncCmd.Flags().StringVar(&opts.Database, "database", metabaseDatabaseName, "Metabase database name")
	syncCmd.Flags().IntVar(&opts.DatabaseID, "database-id", 0, "Metabase database id (overrides --database)")
	syncCmd.Flags().StringVar(&opts.Collection, "collection", "FrameWorks", "Metabase collection name")
	syncCmd.Flags().IntVar(&opts.CollectionID, "collection-id", 0, "Metabase collection id (overrides --collection)")
	syncCmd.Flags().StringVar(&opts.Dashboard, "dashboard", "", "Metabase dashboard name (overrides the spec's dashboard; requires --file)")
	syncCmd.Flags().IntVar(&opts.DashboardID, "dashboard-id", 0, "Metabase dashboard id (overrides --dashboard)")
	syncCmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show changes without writing to Metabase")
	syncCmd.Flags().BoolVar(&opts.Adopt, "adopt", false, "mark matching unmanaged cards as Frameworks-managed")
	syncCmd.Flags().BoolVar(&opts.Force, "force", false, "replace existing unmanaged cards")

	cmd.AddCommand(syncCmd)
	return cmd
}

type metabaseSpecSource struct {
	name    string
	path    string
	content []byte
}

// metabaseSpecSources returns the card specs to sync: the single --file spec
// when given, otherwise every spec embedded in the binary.
func metabaseSpecSources(specPath string) ([]metabaseSpecSource, error) {
	if specPath != "" {
		return []metabaseSpecSource{{name: specPath, path: specPath}}, nil
	}
	entries, err := mbspecs.Content.ReadDir("specs")
	if err != nil {
		return nil, fmt.Errorf("read embedded metabase specs: %w", err)
	}
	var sources []metabaseSpecSource
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		content, err := mbspecs.Content.ReadFile("specs/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded metabase spec %s: %w", entry.Name(), err)
		}
		sources = append(sources, metabaseSpecSource{name: entry.Name(), content: content})
	}
	if len(sources) == 0 {
		return nil, errors.New("no embedded metabase specs found")
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].name < sources[j].name })
	return sources, nil
}

// fillMetabaseFromManifest derives what the flags/env did not provide from
// the cluster manifest: the Metabase URL from its root_domain and
// METABASE_API_KEY from its env_files. It returns the ClickHouse connection
// the database converges onto, nil when the manifest runs no ClickHouse. With
// --url and an API key or session given, a manifest or env_files that cannot
// be read only skips that convergence.
func fillMetabaseFromManifest(cmd *cobra.Command, opts *metabase.SyncOptions) (*metabase.ClickHouseConnection, error) {
	accessGiven := opts.BaseURL != "" && (opts.APIKey != "" || opts.SessionID != "")
	rc, err := resolveClusterManifest(cmd)
	if err != nil {
		if accessGiven {
			fmt.Fprintf(cmd.OutOrStdout(), "No cluster manifest (%v); the ClickHouse database connection is not converged.\n", err)
			return nil, nil
		}
		return nil, fmt.Errorf("resolve cluster manifest for Metabase access (pass --url and --api-key to skip): %w", err)
	}
	defer rc.Cleanup()

	if opts.BaseURL == "" {
		if opts.BaseURL, err = metabaseURL(rc.Manifest); err != nil {
			return nil, fmt.Errorf("%w; pass --url or set $METABASE_URL", err)
		}
	}
	env, err := rc.SharedEnv()
	if err != nil {
		if accessGiven {
			fmt.Fprintf(cmd.OutOrStdout(), "Manifest env_files unreadable (%v); the ClickHouse database connection is not converged.\n", err)
			return nil, nil
		}
		return nil, fmt.Errorf("load manifest env_files: %w", err)
	}
	if opts.APIKey == "" && opts.SessionID == "" {
		opts.APIKey = env["METABASE_API_KEY"]
		if opts.APIKey == "" {
			return nil, errors.New("no Metabase credentials: create an API key in the Administrators group (Metabase → Admin settings → Authentication → API keys), store it with `scripts/sops-env.sh set secrets/<cluster>.env METABASE_API_KEY <key>` in your gitops repo, or pass --api-key / $METABASE_API_KEY")
		}
	}
	conn, ok, err := metabaseClickHouseConnection(rc.Manifest, env)
	if err != nil || !ok {
		return nil, err
	}
	return &conn, nil
}

// metabaseDatabaseName is the Metabase database the managed cards query.
const metabaseDatabaseName = "FrameWorks ClickHouse"

// metabaseURL is the public Metabase URL the manifest's root_domain derives.
func metabaseURL(manifest *inventory.Manifest) (string, error) {
	fqdn, ok := pkgdns.ServiceFQDN("metabase", manifest.RootDomain)
	if !ok || fqdn == "" {
		return "", errors.New("manifest has no root_domain to derive the Metabase URL from")
	}
	return "https://" + fqdn, nil
}

// convergeProvisionedMetabaseDatabase converges the Metabase ClickHouse
// database onto the manifest once provisioning has validated Metabase. The
// Metabase API key exists only after an operator finished Metabase's setup
// and created one, so without METABASE_API_KEY, or with a key outside the
// Administrators group (which cannot read connections), it warns with what
// the operator must do and changes nothing.
func convergeProvisionedMetabaseDatabase(ctx context.Context, out io.Writer, manifest *inventory.Manifest, env map[string]string) error {
	apiKey := env["METABASE_API_KEY"]
	if apiKey == "" {
		fmt.Fprintln(out, "  Metabase: no METABASE_API_KEY in the manifest env_files, so its ClickHouse database is not converged; after creating an API key in Metabase's Administrators group (Admin settings → Authentication → API keys) and storing it, run `frameworks cluster metabase sync`")
		return nil
	}
	conn, ok, err := metabaseClickHouseConnection(manifest, env)
	if err != nil || !ok {
		return err
	}
	baseURL, err := metabaseURL(manifest)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err = metabase.EnsureClickHouseDatabase(ctx, metabase.Access{BaseURL: baseURL, APIKey: apiKey}, metabaseDatabaseName, 0, conn, false, &linePrefixWriter{w: out, prefix: "  Metabase: "})
	if errors.Is(err, metabase.ErrConnectionHidden) {
		fmt.Fprintf(out, "  Metabase: WARNING: the ClickHouse database is not converged: %v; then run `frameworks cluster metabase sync`\n", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("converge Metabase database %q: %w", metabaseDatabaseName, err)
	}
	return nil
}

// metabaseClickHouseConnection is the connection the Metabase ClickHouse
// database must hold, from the manifest and its env_files; ok is false when
// the manifest runs no ClickHouse.
func metabaseClickHouseConnection(manifest *inventory.Manifest, env map[string]string) (metabase.ClickHouseConnection, bool, error) {
	conn, ok, err := metabaseClickHouseTarget(manifest)
	if err != nil || !ok {
		return conn, ok, err
	}
	conn.Password = env["CLICKHOUSE_ANALYTICS_PASSWORD"]
	if conn.Password == "" {
		return conn, false, errors.New("CLICKHOUSE_ANALYTICS_PASSWORD missing from manifest env_files — the Metabase ClickHouse database authenticates as frameworks_analytics; set it with `scripts/sops-env.sh set secrets/<cluster>.env CLICKHOUSE_ANALYTICS_PASSWORD <value>` in your gitops repo")
	}
	return conn, true, nil
}

// metabaseClickHouseTarget is metabaseClickHouseConnection without the
// password: what a stored connection is compared against.
func metabaseClickHouseTarget(manifest *inventory.Manifest) (metabase.ClickHouseConnection, bool, error) {
	if manifest == nil {
		return metabase.ClickHouseConnection{}, false, nil
	}
	ch := manifest.Infrastructure.ClickHouse
	if ch == nil || !ch.Enabled {
		return metabase.ClickHouseConnection{}, false, nil
	}
	host, err := clickHouseAnalyticsHost(manifest)
	if err != nil {
		return metabase.ClickHouseConnection{}, false, err
	}
	dbName := "periscope"
	if len(ch.Databases) > 0 && strings.TrimSpace(ch.Databases[0]) != "" {
		dbName = strings.TrimSpace(ch.Databases[0])
	}
	return metabase.ClickHouseConnection{
		Host:   host,
		Port:   servicedefs.ClickHouseHTTPPort,
		User:   clickHouseAnalyticsUser,
		DBName: dbName,
	}, true, nil
}

// clickHouseAnalyticsUser is the one analytics read identity, provisioned by
// the clickhouse role in users.d and reachable from the mesh. The role's
// `readonly` user is localhost-only.
const clickHouseAnalyticsUser = "frameworks_analytics"

// clickHouseAnalyticsHost is the mesh hostname analytics readers (Grafana,
// Metabase) query ClickHouse on: the read endpoint periscope-query follows,
// else the coordinator node.
func clickHouseAnalyticsHost(manifest *inventory.Manifest) (string, error) {
	ch := manifest.Infrastructure.ClickHouse
	hostName := firstNonEmpty(ch.EndpointFor("periscope-query"), ch.CoordinatorHost())
	meshHost := manifestMeshHostname(manifest, hostName)
	if meshHost == "" {
		return "", fmt.Errorf("ClickHouse host %q not found in manifest hosts", hostName)
	}
	return meshHost, nil
}
