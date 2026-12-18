package database

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every pool's holds are exposed per service, pool, routine and caller; two
// pools under the same names add up instead of colliding.
func TestConnectionHoldCollectorExposesEachSite(t *testing.T) {
	sweep := holdSite{routine: "jobs.(*ChapterSweeper).run", caller: "foghorndb.(*Queries).ListActiveDVRChapterPolicies"}
	first := newConnectionHolds("foghorn", PoolBackground)
	first.record(sweep, 300*time.Millisecond)
	first.record(sweep, 1500*time.Millisecond)
	second := newConnectionHolds("foghorn", PoolBackground)
	second.record(sweep, 200*time.Millisecond)
	unnamed := newConnectionHolds("", "")
	unnamed.record(holdSite{routine: "main.main", caller: "main.run"}, 100*time.Millisecond)

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newConnectionHoldCollector(func() []*connectionHolds { return []*connectionHolds{first, second, unnamed} }))

	want := `
# HELP frameworks_database_connection_holds_total Database connections taken from a pool, by the goroutine routine and caller that held them.
# TYPE frameworks_database_connection_holds_total counter
frameworks_database_connection_holds_total{caller="foghorndb.(*Queries).ListActiveDVRChapterPolicies",pool="background",routine="jobs.(*ChapterSweeper).run",service="foghorn"} 3
frameworks_database_connection_holds_total{caller="main.run",pool="primary",routine="main.main",service="unknown"} 1
# HELP frameworks_database_connection_long_holds_total Database connections held out of a pool for at least 1s, by the goroutine routine and caller that held them.
# TYPE frameworks_database_connection_long_holds_total counter
frameworks_database_connection_long_holds_total{caller="foghorndb.(*Queries).ListActiveDVRChapterPolicies",pool="background",routine="jobs.(*ChapterSweeper).run",service="foghorn"} 1
frameworks_database_connection_long_holds_total{caller="main.run",pool="primary",routine="main.main",service="unknown"} 0
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "frameworks_database_connection_holds_total", "frameworks_database_connection_long_holds_total"); err != nil {
		t.Fatal(err)
	}
	seconds, err := testutil.GatherAndCount(reg, "frameworks_database_connection_hold_seconds_total")
	if err != nil || seconds != 2 {
		t.Fatalf("hold seconds series = %d, %v; want 2", seconds, err)
	}
}
