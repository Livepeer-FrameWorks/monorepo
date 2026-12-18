package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/lib/pq"
)

const postgresCollationCheckName = "Postgres collation versions"

// postgresCollationQuery lists every database whose default collation carries a version (libc or ICU providers; C
// and POSIX carry none) with the version recorded at creation or last refresh and the version the server's collation
// library reports now. The server computes the current version from the library it runs with, so the answer is the
// host's.
const postgresCollationQuery = `SELECT datname, datcollversion, COALESCE(pg_database_collation_actual_version(oid), '') FROM pg_database WHERE datallowconn AND datcollversion IS NOT NULL ORDER BY datname`

// postgresCollationTarget is one server whose databases the check reads: a YugabyteDB tserver, the primary
// PostgreSQL server or a named PostgreSQL instance.
type postgresCollationTarget struct {
	Label    string
	Host     inventory.Host
	Port     int
	Yugabyte bool
}

// postgresCollationDatabase is one database with a versioned default collation.
type postgresCollationDatabase struct {
	Name     string
	Recorded string
	Actual   string
}

// postgresCollationReading is what one target reports, or why it could not be read.
type postgresCollationReading struct {
	Target    string
	Databases []postgresCollationDatabase
	Err       string
}

type postgresCollationQueryFunc func(ctx context.Context, target postgresCollationTarget) ([]postgresCollationDatabase, error)

// doctorPostgresCollations reads the collation versions of every PostgreSQL-compatible server in the manifest.
func doctorPostgresCollations(ctx context.Context, sshPool *fwssh.Pool, manifest *inventory.Manifest, pg *inventory.PostgresConfig) (*health.CheckResult, ux.NextStep) {
	targets, missing := postgresCollationTargets(manifest, pg)
	query := postgresCollationSSHQuery(func(host inventory.Host) (fwssh.Runner, error) {
		if sshPool == nil {
			return nil, fmt.Errorf("ssh pool is nil")
		}
		return getRunner(host, sshPool)
	})
	return summarizePostgresCollations(append(readPostgresCollations(ctx, targets, query), missing...))
}

// postgresCollationTargets lists every tserver of a YugabyteDB deployment (each computes the current version from
// its own host's libraries) or the primary PostgreSQL host, then every named PostgreSQL instance. A host the manifest
// does not define is returned as an unreadable reading.
func postgresCollationTargets(manifest *inventory.Manifest, pg *inventory.PostgresConfig) ([]postgresCollationTarget, []postgresCollationReading) {
	if manifest == nil || pg == nil || !pg.Enabled {
		return nil, nil
	}
	var targets []postgresCollationTarget
	var missing []postgresCollationReading
	add := func(label, hostName string, port int, yugabyte bool) {
		host, ok := manifest.GetHost(hostName)
		if !ok {
			missing = append(missing, postgresCollationReading{Target: label, Err: fmt.Sprintf("host %q not found in manifest", hostName)})
			return
		}
		targets = append(targets, postgresCollationTarget{Label: label, Host: host, Port: port, Yugabyte: yugabyte})
	}
	if pg.IsYugabyte() {
		for _, host := range postgresCandidateHosts(manifest, pg) {
			add("yugabyte@"+host.Name, host.Name, pg.EffectivePort(), true)
		}
	} else if pg.Host != "" {
		add("postgres@"+pg.Host, pg.Host, pg.EffectivePort(), false)
	}
	for _, inst := range pg.Instances {
		port := inst.Port
		if port == 0 {
			port = servicedefs.PostgresPort
		}
		add(inst.Name+"@"+inst.Host, inst.Host, port, false)
	}
	return targets, missing
}

// postgresCollationSSHQuery runs the query on the target's host: through the node's ysqlsh for a tserver, and as
// the postgres user over the Unix socket for PostgreSQL, which listens on loopback and the mesh address only.
func postgresCollationSSHQuery(runnerFor yugabyteHostRunner) postgresCollationQueryFunc {
	return func(ctx context.Context, target postgresCollationTarget) ([]postgresCollationDatabase, error) {
		var databases []postgresCollationDatabase
		scan := func(scan func(dest ...any) error) error {
			var db postgresCollationDatabase
			if err := scan(&db.Name, &db.Recorded, &db.Actual); err != nil {
				return err
			}
			databases = append(databases, db)
			return nil
		}
		if target.Yugabyte {
			results, err := runYugabyteLocalQueries(ctx, runnerFor, target.Host, target.Port, []provisioner.YugabyteLocalQuery{{Database: "yugabyte", SQL: postgresCollationQuery}})
			if err != nil {
				return nil, err
			}
			return databases, results[0].Scan(scan)
		}
		runner, err := runnerFor(target.Host)
		if err != nil {
			return nil, err
		}
		exec := &provisioner.SSHExecutor{Runner: runner, UsePeerAuth: true}
		return databases, exec.QueryRows(ctx, provisioner.ConnParams{Port: target.Port, User: "postgres", Database: "postgres"}, postgresCollationQuery, nil, scan)
	}
}

func readPostgresCollations(ctx context.Context, targets []postgresCollationTarget, query postgresCollationQueryFunc) []postgresCollationReading {
	out := make([]postgresCollationReading, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() {
			queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			reading := postgresCollationReading{Target: target.Label}
			databases, err := query(queryCtx, target)
			if err != nil {
				reading.Err = err.Error()
			}
			reading.Databases = databases
			out[i] = reading
		})
	}
	wg.Wait()
	return out
}

// summarizePostgresCollations fails when a database's collation library now reports another version than the one
// the database recorded. Text indexes under that collation were built in the old sort order, so lookups can miss rows
// and unique indexes can admit duplicates until they are rebuilt.
//
// The step names the statements for each drifted database. REINDEX rebuilds its indexes in the library's current
// order, and a unique index that now holds duplicates fails there and names them. REFRESH records the version only
// after that, so the warning stays until the rebuild succeeded.
func summarizePostgresCollations(readings []postgresCollationReading) (*health.CheckResult, ux.NextStep) {
	result := &health.CheckResult{Name: "postgres_collation_versions", CheckedAt: time.Now(), Metadata: map[string]string{"check_kind": "data_integrity"}}
	sort.Slice(readings, func(i, j int) bool { return readings[i].Target < readings[j].Target })
	var drifted, unread, stmts []string
	versioned := 0
	for _, reading := range readings {
		if reading.Err != "" {
			unread = append(unread, fmt.Sprintf("%s: %s", reading.Target, reading.Err))
			result.Metadata[reading.Target] = "error: " + reading.Err
			continue
		}
		var lines []string
		for _, db := range reading.Databases {
			versioned++
			if db.Recorded == db.Actual {
				lines = append(lines, fmt.Sprintf("%s=%s", db.Name, db.Recorded))
				continue
			}
			actual := db.Actual
			if actual == "" {
				actual = "none"
			}
			lines = append(lines, fmt.Sprintf("%s=%s->%s", db.Name, db.Recorded, actual))
			drifted = append(drifted, fmt.Sprintf("%s on %s (recorded %s, library now %s)", db.Name, reading.Target, db.Recorded, actual))
			stmts = append(stmts, fmt.Sprintf("[%s, database %s] REINDEX DATABASE %s; ALTER DATABASE %s REFRESH COLLATION VERSION;",
				reading.Target, db.Name, pq.QuoteIdentifier(db.Name), pq.QuoteIdentifier(db.Name)))
		}
		if len(lines) == 0 {
			result.Metadata[reading.Target] = "no versioned collations"
		} else {
			result.Metadata[reading.Target] = strings.Join(lines, " ")
		}
	}
	switch {
	case len(drifted) > 0:
		result.Status = "unhealthy"
		parts := []string{fmt.Sprintf("collation version changed under %s; indexes on text in these databases may be ordered by the old version", strings.Join(drifted, "; "))}
		if len(unread) > 0 {
			parts = append(parts, "could not read "+strings.Join(unread, " | "))
		}
		result.Error = strings.Join(parts, "; ")
	case len(unread) > 0:
		result.Status = "degraded"
		result.Error = "could not read " + strings.Join(unread, " | ")
	default:
		result.OK = true
		result.Status = "healthy"
		result.Message = fmt.Sprintf("%d database(s) with a versioned collation on %d server(s) match their collation library", versioned, len(readings))
	}
	if len(stmts) == 0 {
		return result, doctorServiceRemediation(postgresCollationCheckName)
	}
	return result, ux.NextStep{
		Cmd: strings.Join(stmts, "  "),
		Why: "Run each pair connected to that database as its owner or a superuser; REINDEX blocks writes to each table while its indexes rebuild. Resolve duplicate rows a unique index reports, then rerun it.",
	}
}
