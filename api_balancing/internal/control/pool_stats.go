package control

import (
	"database/sql"

	"frameworks/api_balancing/internal/state"
)

// DatabasePoolStats reports database/sql's statistics for this replica's foreground, background, live and
// inventory pools. A pool that falls back to another one is reported once, under the name of the pool it is.
func DatabasePoolStats() []state.DatabasePoolStats {
	var out []state.DatabasePoolStats
	seen := make(map[*sql.DB]bool)
	for _, pool := range []struct {
		name string
		db   *sql.DB
	}{{"foreground", db}, {"background", bgDB}, {"live", livePool}, {"inventory", invDB}} {
		if pool.db == nil || seen[pool.db] {
			continue
		}
		seen[pool.db] = true
		s := pool.db.Stats()
		out = append(out, state.DatabasePoolStats{
			Name: pool.name, MaxOpen: s.MaxOpenConnections, Open: s.OpenConnections, InUse: s.InUse, Idle: s.Idle,
			WaitCount: s.WaitCount, WaitDurationMs: s.WaitDuration.Milliseconds(),
			MaxIdleClosed: s.MaxIdleClosed, MaxIdleTimeClosed: s.MaxIdleTimeClosed, MaxLifetimeClosed: s.MaxLifetimeClosed,
		})
	}
	return out
}
