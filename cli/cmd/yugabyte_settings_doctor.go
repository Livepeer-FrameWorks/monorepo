package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"
	pkgdatabase "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// yugabyteServiceConnections is the most connections one manifest service entry opens against the primary
// database: one full pool per process.
type yugabyteServiceConnections struct {
	Service     string
	Replicas    int
	Connections int
}

// yugabyteTserverSettings is what one tserver's YSQL reports about the settings the platform depends on.
type yugabyteTserverSettings struct {
	Host               string
	MaxConnections     int
	DefaultIsolation   string
	EffectiveIsolation string
	Err                string
}

// yugabyteSettingsQuery reads the tserver's connection limit and the isolation level a new session actually runs
// at; YugabyteDB reports repeatable read there when read committed is not enabled. The effective level is empty on a
// release without that setting.
const yugabyteSettingsQuery = `SELECT current_setting('max_connections'), current_setting('default_transaction_isolation'), COALESCE(current_setting('yb_effective_transaction_isolation_level', true), '')`

// doctorYugabyteSettings reads every tserver's connection limit and isolation level through the same SSH and local
// YSQL path as the layout check, and compares the connection limits with what the manifest's database-backed
// services can open.
func doctorYugabyteSettings(ctx context.Context, sshPool *fwssh.Pool, manifest *inventory.Manifest, pg *inventory.PostgresConfig) *health.CheckResult {
	tservers := readYugabyteSettings(ctx, yugabytePoolRunner(sshPool), postgresCandidateHosts(manifest, pg), pg.EffectivePort())
	return summarizeYugabyteSettings(tservers, yugabyteConnectionDemand(manifest))
}

// yugabyteConnectionDemand lists every enabled database-backed service entry on the primary database deployment
// with its process count and the connections those processes can open, sorted by entry.
func yugabyteConnectionDemand(manifest *inventory.Manifest) []yugabyteServiceConnections {
	if manifest == nil {
		return nil
	}
	pool := pkgdatabase.DefaultConfig().MaxOpenConns
	var out []yugabyteServiceConnections
	for name, svc := range manifest.Services {
		deploy := svc.Deploy
		if deploy == "" {
			deploy = name
		}
		if !svc.Enabled || !serviceIsDatabaseBacked(deploy) || manifest.ServiceDatabaseDeployment(name) != inventory.PrimaryDatabaseDeployment {
			continue
		}
		replicas := len(serviceHosts(svc))
		if replicas == 0 {
			continue
		}
		out = append(out, yugabyteServiceConnections{Service: name, Replicas: replicas, Connections: replicas * pool})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

// readYugabyteSettings reads every tserver concurrently, each in one SSH command. A tserver that cannot be read
// carries the reason.
func readYugabyteSettings(ctx context.Context, runnerFor yugabyteHostRunner, hosts []inventory.Host, port int) []yugabyteTserverSettings {
	out := make([]yugabyteTserverSettings, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			settings := yugabyteTserverSettings{Host: host.Name}
			queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			results, err := runYugabyteLocalQueries(queryCtx, runnerFor, host, port, []provisioner.YugabyteLocalQuery{{Database: "yugabyte", SQL: yugabyteSettingsQuery}})
			if err == nil {
				err = results[0].Scan(func(scan func(dest ...any) error) error {
					return scan(&settings.MaxConnections, &settings.DefaultIsolation, &settings.EffectiveIsolation)
				})
			}
			if err != nil {
				settings.Err = err.Error()
			} else if settings.MaxConnections == 0 {
				settings.Err = "no settings returned"
			}
			out[i] = settings
		})
	}
	wg.Wait()
	return out
}

// summarizeYugabyteSettings fails when read committed is off on a tserver or the services can open more connections
// than the tservers accept together, and warns when the tservers left after one fails cannot hold them: the driver
// spreads connections over the tservers that answer.
func summarizeYugabyteSettings(tservers []yugabyteTserverSettings, demand []yugabyteServiceConnections) *health.CheckResult {
	result := &health.CheckResult{Name: "yugabyte_settings", CheckedAt: time.Now(), Metadata: map[string]string{"check_kind": "database_settings"}}
	total, processes := 0, 0
	for _, d := range demand {
		total += d.Connections
		processes += d.Replicas
		result.Metadata["demand."+d.Service] = fmt.Sprintf("%d x %d = %d", d.Replicas, d.Connections/max(d.Replicas, 1), d.Connections)
	}
	var unread, noReadCommitted, unknownIsolation []string
	capacity, smallest, readable := 0, 0, 0
	for _, ts := range tservers {
		if ts.Err != "" {
			unread = append(unread, fmt.Sprintf("%s: %s", ts.Host, ts.Err))
			result.Metadata[ts.Host] = "error: " + ts.Err
			continue
		}
		readable++
		capacity += ts.MaxConnections
		if smallest == 0 || ts.MaxConnections < smallest {
			smallest = ts.MaxConnections
		}
		isolation := ts.EffectiveIsolation
		switch {
		case isolation == "":
			isolation = "unknown (default " + ts.DefaultIsolation + ")"
			unknownIsolation = append(unknownIsolation, ts.Host)
		case isolation != "read committed":
			noReadCommitted = append(noReadCommitted, ts.Host)
		}
		result.Metadata[ts.Host] = fmt.Sprintf("max_connections=%d isolation=%s", ts.MaxConnections, isolation)
	}
	sort.Strings(unread)
	sort.Strings(noReadCommitted)
	sort.Strings(unknownIsolation)

	var failures, problems, warnings []string
	if len(noReadCommitted) > 0 {
		failures = append(failures, fmt.Sprintf("read committed is off on %s; the platform's transactions assume it (yb_enable_read_committed_isolation)", strings.Join(noReadCommitted, ", ")))
	}
	if readable > 0 && total > capacity {
		failures = append(failures, fmt.Sprintf("services can open %d connections but the %d tserver(s) accept %d together", total, readable, capacity))
	}
	if len(unread) > 0 {
		problems = append(problems, fmt.Sprintf("could not read %s", strings.Join(unread, " | ")))
	}
	if len(unknownIsolation) > 0 {
		problems = append(problems, fmt.Sprintf("this YugabyteDB release does not report the effective isolation level on %s", strings.Join(unknownIsolation, ", ")))
	}
	if readable > 1 && total <= capacity && total > capacity-smallest {
		warnings = append(warnings, fmt.Sprintf("services can open %d connections; after one tserver fails the others accept only %d", total, capacity-smallest))
	}
	switch {
	case len(failures) > 0:
		result.Status = "unhealthy"
		result.Error = strings.Join(append(append(failures, problems...), warnings...), "; ")
	case len(problems) > 0:
		result.Status = "degraded"
		result.Error = strings.Join(append(problems, warnings...), "; ")
	case len(warnings) > 0:
		result.Status = yugabyteLayoutWarning
		result.Error = strings.Join(warnings, "; ")
	default:
		result.OK = true
		result.Status = "healthy"
		fit := "fit"
		if readable > 1 {
			fit = "fit with one tserver down"
		}
		result.Message = fmt.Sprintf("%d tserver(s) accept %d connections; %d connections from %d service processes %s; read committed on", readable, capacity, total, processes, fit)
	}
	return result
}
