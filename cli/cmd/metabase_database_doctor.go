package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/metabase"
)

const metabaseDatabaseCheckName = "Metabase ClickHouse database"

// metabaseEnabled reports whether the manifest runs Metabase.
func metabaseEnabled(manifest *inventory.Manifest) bool {
	if svc, ok := manifest.Observability["metabase"]; ok && svc.Enabled {
		return true
	}
	svc, ok := manifest.Services["metabase"]
	return ok && svc.Enabled
}

// doctorMetabaseDatabase reads the Metabase ClickHouse database through the
// Metabase API and fails when its stored connection is not where the manifest
// places ClickHouse: every Metabase question then fails to connect. Without
// METABASE_API_KEY, or with a key outside the Administrators group, the
// connection cannot be read, which is a warning, not a pass or a failure.
func doctorMetabaseDatabase(ctx context.Context, manifest *inventory.Manifest, env map[string]string) doctorOutcome {
	result := &health.CheckResult{Name: "metabase_clickhouse_database", CheckedAt: time.Now(), Metadata: map[string]string{"check_kind": "config"}}
	step := ux.NextStep{
		Cmd: "frameworks cluster metabase sync",
		Why: "Rewrites the Metabase ClickHouse database's host, port, user, database and password from the manifest and keeps its other connection settings; Metabase questions fail to connect until then.",
	}
	apiKey := env["METABASE_API_KEY"]
	if apiKey == "" {
		return doctorOutcome{note: metabaseDatabaseCheckName + ": not checked; no METABASE_API_KEY in the manifest env_files"}
	}
	want, _, err := metabaseClickHouseTarget(manifest)
	if err != nil {
		result.Status = "unhealthy"
		result.Error = err.Error()
		return doctorResultOutcome(result, step)
	}
	baseURL, err := metabaseURL(manifest)
	if err != nil {
		result.Status = "unhealthy"
		result.Error = err.Error()
		return doctorResultOutcome(result, step)
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := metabase.InspectClickHouseDatabase(readCtx, metabase.Access{BaseURL: baseURL, APIKey: apiKey}, metabaseDatabaseName, 0, want)
	switch {
	case errors.Is(err, metabase.ErrConnectionHidden):
		return doctorOutcome{note: fmt.Sprintf("%s: not checked; %v, then run `frameworks cluster metabase sync`", metabaseDatabaseCheckName, err)}
	case err != nil:
		result.Status = "degraded"
		result.Error = fmt.Sprintf("could not read the Metabase database %q at %s: %v", metabaseDatabaseName, baseURL, err)
	case !state.Found:
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("Metabase at %s has no database %q, so the managed cards have nothing to query", baseURL, metabaseDatabaseName)
	case len(state.Drift) > 0:
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("Metabase database %q (id %d) does not connect where the manifest places ClickHouse: %s", metabaseDatabaseName, state.ID, state.DriftSummary())
	default:
		result.OK = true
		result.Status = "healthy"
		result.Message = fmt.Sprintf("Metabase database %q connects to %s:%d as %s, database %s", metabaseDatabaseName, want.Host, want.Port, want.User, want.DBName)
	}
	return doctorResultOutcome(result, step)
}
