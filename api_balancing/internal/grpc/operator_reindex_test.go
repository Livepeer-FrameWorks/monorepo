package grpc

import (
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

func TestReindexPlan(t *testing.T) {
	current := foghorndb.GetInspectedAssetRow{DtshSynced: true, DtshVersion: sql.NullInt64{Int64: 10, Valid: true}}
	outdated := foghorndb.GetInspectedAssetRow{DtshSynced: true, DtshVersion: sql.NullInt64{Int64: 9, Valid: true}}
	missing := foghorndb.GetInspectedAssetRow{}
	for name, tc := range map[string]struct {
		asset              foghorndb.GetInspectedAssetRow
		force              bool
		status             string
		invalidateExisting bool
	}{
		"current index is kept":                       {current, false, "current", false},
		"outdated index is rebuilt":                   {outdated, false, "queued", false},
		"missing index is built":                      {missing, false, "queued", false},
		"forced rebuild replaces a current index":     {current, true, "queued", true},
		"forced rebuild replaces an outdated index":   {outdated, true, "queued", true},
		"forced rebuild of a missing index builds it": {missing, true, "queued", false},
	} {
		t.Run(name, func(t *testing.T) {
			status, invalidate := reindexPlan(tc.asset, 10, tc.force)
			if status != tc.status || invalidate != tc.invalidateExisting {
				t.Fatalf("reindexPlan = (%q, invalidate %t), want (%q, invalidate %t)", status, invalidate, tc.status, tc.invalidateExisting)
			}
		})
	}
}
