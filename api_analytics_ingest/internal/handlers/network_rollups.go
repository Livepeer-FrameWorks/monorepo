package handlers

import (
	"context"
	"fmt"
	"time"

	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

type networkScope struct{ Tenant, Network, Environment string }

// StartNetworkRollups rebuilds changed buckets within the retained source window.
// Ownership comes from successfully ingested events, never from a caller-supplied tenant.
func (h *AnalyticsHandler) StartNetworkRollups(ctx context.Context, lease LedgerLease) {
	go func() {
		// A scope's first pass in this process covers every retained row; later
		// passes cover only rows inserted after the previous pass's cutoff.
		cursors := map[networkScope]time.Time{}
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			h.networkScopes.Range(func(key, _ any) bool {
				scope, ok := key.(networkScope)
				if !ok {
					return true
				}
				passCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				release, acquired, err := lease.TryAcquire(passCtx, "network-observations:"+scope.Tenant+":"+scope.Network+":"+scope.Environment)
				if err != nil {
					h.logger.WithError(err).Warn("Network rollup lease unavailable")
					return true
				}
				if !acquired {
					return true
				}
				defer func() {
					unlock, stop := context.WithTimeout(context.Background(), 5*time.Second)
					defer stop()
					if releaseErr := release(unlock); releaseErr != nil {
						h.logger.WithError(releaseErr).Warn("Network rollup lease release failed")
					}
				}()
				cutoff, err := h.networkRollupCutoff(passCtx)
				if err != nil {
					h.logger.WithError(err).Warn("Network rollup cutoff unavailable; retaining cursor")
					return true
				}
				after, seen := cursors[scope]
				if !seen {
					after = time.Unix(0, 0).UTC()
				}
				for _, interval := range obs.RollupIntervals {
					if err = obs.RebuildRollups(passCtx, h.clickhouse, scope.Tenant, scope.Network, scope.Environment, after, cutoff, interval); err != nil {
						h.logger.WithError(err).Warn("Network rollup rebuild failed; retaining cursor")
						return true
					}
				}
				if cutoff.After(after) {
					cursors[scope] = cutoff
				}
				return ctx.Err() == nil
			})
		}
	}()
}

// networkRollupCutoff reads the cutoff from the ClickHouse clock, the clock
// that stamps inserted_at, so host clock skew cannot move rows across it.
func (h *AnalyticsHandler) networkRollupCutoff(ctx context.Context) (time.Time, error) {
	rows, err := h.clickhouse.Query(ctx, "SELECT now64(3,'UTC')-toIntervalMillisecond(?)", obs.RollupVisibilityLag.Milliseconds())
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return time.Time{}, err
		}
		return time.Time{}, fmt.Errorf("network rollup cutoff returned no row")
	}
	var cutoff time.Time
	if err = rows.Scan(&cutoff); err != nil {
		return time.Time{}, err
	}
	return cutoff.UTC(), rows.Err()
}
