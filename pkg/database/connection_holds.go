package database

import (
	"database/sql"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// LongConnectionHold is the hold duration ConnectionHold.LongHolds counts
// from. A pool's waiters queue behind its longest holds, and a hold this long
// is several database round trips even across regions.
const LongConnectionHold = time.Second

// ConnectionHold is the cumulative use of one pool's connections by one code
// site: Routine is the function that started the goroutine and Caller the
// first function outside database/sql, the driver and this package that took
// the connection. A hold lasts from the moment the pool hands the connection
// out until it is returned, so it includes every statement of a transaction
// and the caller's own work between them, and excludes the wait for it.
type ConnectionHold struct {
	Routine   string
	Caller    string
	Holds     uint64
	Seconds   float64
	LongHolds uint64
}

type holdSite struct {
	routine string
	caller  string
}

type holdTotals struct {
	holds     uint64
	seconds   float64
	longHolds uint64
}

// connectionHolds is the hold totals of one pool, which metrics label with the
// pool's service and pool names.
type connectionHolds struct {
	service string
	pool    string
	mu      sync.Mutex
	totals  map[holdSite]*holdTotals
}

func newConnectionHolds(service, pool string) *connectionHolds {
	if service == "" {
		service = "unknown"
	}
	if pool == "" {
		pool = PoolPrimary
	}
	return &connectionHolds{service: service, pool: pool, totals: make(map[holdSite]*holdTotals)}
}

func (h *connectionHolds) record(site holdSite, held time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	totals := h.totals[site]
	if totals == nil {
		totals = &holdTotals{}
		h.totals[site] = totals
	}
	totals.holds++
	totals.seconds += held.Seconds()
	if held >= LongConnectionHold {
		totals.longHolds++
	}
}

// poolHolds maps each pool Connect returned to its hold totals.
var poolHolds sync.Map

// ConnectionHolds returns the finished holds of a pool Connect returned,
// ordered by routine and caller. A pool from elsewhere has none.
func ConnectionHolds(db *sql.DB) []ConnectionHold {
	value, _ := poolHolds.Load(db)
	holds, ok := value.(*connectionHolds)
	if !ok {
		return nil
	}
	return holds.snapshot()
}

func (holds *connectionHolds) snapshot() []ConnectionHold {
	holds.mu.Lock()
	out := make([]ConnectionHold, 0, len(holds.totals))
	for site, totals := range holds.totals {
		out = append(out, ConnectionHold{
			Routine:   site.routine,
			Caller:    site.caller,
			Holds:     totals.holds,
			Seconds:   totals.seconds,
			LongHolds: totals.longHolds,
		})
	}
	holds.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Routine != out[j].Routine {
			return out[i].Routine < out[j].Routine
		}
		return out[i].Caller < out[j].Caller
	})
	return out
}

// connectionHoldCollector exposes the holds of every pool Connect returned at
// scrape time, one series per service, pool, routine and caller:
//   - frameworks_database_connection_holds_total
//   - frameworks_database_connection_hold_seconds_total
//   - frameworks_database_connection_long_holds_total
//
// Pools that share a service and pool name, which only tests open, are summed.
type connectionHoldCollector struct {
	pools                  func() []*connectionHolds
	holds, seconds, longer *prometheus.Desc
}

func newConnectionHoldCollector(pools func() []*connectionHolds) *connectionHoldCollector {
	labels := []string{"service", "pool", "routine", "caller"}
	return &connectionHoldCollector{
		pools:   pools,
		holds:   prometheus.NewDesc("frameworks_database_connection_holds_total", "Database connections taken from a pool, by the goroutine routine and caller that held them.", labels, nil),
		seconds: prometheus.NewDesc("frameworks_database_connection_hold_seconds_total", "Time database connections were held out of a pool, by the goroutine routine and caller that held them.", labels, nil),
		longer:  prometheus.NewDesc("frameworks_database_connection_long_holds_total", "Database connections held out of a pool for at least "+LongConnectionHold.String()+", by the goroutine routine and caller that held them.", labels, nil),
	}
}

func registeredPools() []*connectionHolds {
	var pools []*connectionHolds
	poolHolds.Range(func(_, value any) bool {
		if holds, ok := value.(*connectionHolds); ok {
			pools = append(pools, holds)
		}
		return true
	})
	return pools
}

func (c *connectionHoldCollector) Describe(out chan<- *prometheus.Desc) {
	out <- c.holds
	out <- c.seconds
	out <- c.longer
}

func (c *connectionHoldCollector) Collect(out chan<- prometheus.Metric) {
	type seriesKey struct{ service, pool, routine, caller string }
	series := make(map[seriesKey]*ConnectionHold)
	for _, pool := range c.pools() {
		for _, hold := range pool.snapshot() {
			key := seriesKey{pool.service, pool.pool, hold.Routine, hold.Caller}
			sum := series[key]
			if sum == nil {
				sum = &ConnectionHold{}
				series[key] = sum
			}
			sum.Holds += hold.Holds
			sum.Seconds += hold.Seconds
			sum.LongHolds += hold.LongHolds
		}
	}
	for key, hold := range series {
		labels := []string{key.service, key.pool, key.routine, key.caller}
		out <- prometheus.MustNewConstMetric(c.holds, prometheus.CounterValue, float64(hold.Holds), labels...)
		out <- prometheus.MustNewConstMetric(c.seconds, prometheus.CounterValue, hold.Seconds, labels...)
		out <- prometheus.MustNewConstMetric(c.longer, prometheus.CounterValue, float64(hold.LongHolds), labels...)
	}
}

// connectionHold tracks the current hold of one physical connection.
// database/sql calls its methods with the connection's own lock held, so they
// never run concurrently for one connection.
type connectionHold struct {
	holds *connectionHolds
	site  holdSite
	start time.Time
}

// begin starts a hold for the goroutine taking the connection. database/sql's
// connection opener also opens connections, for callers already waiting; its
// own stack names no caller, and that first hold goes unrecorded.
func (h *connectionHold) begin() {
	if h.holds == nil {
		return
	}
	site, ok := currentHoldSite()
	if !ok {
		h.start = time.Time{}
		return
	}
	h.site = site
	h.start = time.Now()
}

func (h *connectionHold) end() {
	if h.holds == nil || h.start.IsZero() {
		return
	}
	h.holds.record(h.site, time.Since(h.start))
	h.start = time.Time{}
}

// holdStackDepth bounds the frames read per checkout. A deeper stack keeps its
// caller and reports the deepest frame read as its routine.
const holdStackDepth = 128

var databasePackagePrefix = func() string {
	name := runtime.FuncForPC(reflect.ValueOf(Connect).Pointer()).Name()
	return strings.TrimSuffix(name, "Connect")
}()

var connectionLayerPrefixes = []string{
	"database/sql.",
	"github.com/yugabyte/pgx/",
	"github.com/jackc/",
}

func isConnectionLayer(frame runtime.Frame) bool {
	if strings.HasPrefix(frame.Function, databasePackagePrefix) {
		return !strings.HasSuffix(frame.File, "_test.go")
	}
	for _, prefix := range connectionLayerPrefixes {
		if strings.HasPrefix(frame.Function, prefix) {
			return true
		}
	}
	return false
}

func currentHoldSite() (holdSite, bool) {
	var pcs [holdStackDepth]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var site holdSite
	for {
		frame, more := frames.Next()
		if frame.Function != "" && !strings.HasPrefix(frame.Function, "runtime.") {
			if site.caller == "" && !isConnectionLayer(frame) {
				site.caller = shortFunctionName(frame.Function)
			}
			site.routine = shortFunctionName(frame.Function)
		}
		if !more {
			break
		}
	}
	return site, site.caller != ""
}

// shortFunctionName drops the import path before the package name, so
// ".../api_balancing/internal/jobs.(*ChapterSweeper).run" becomes
// "jobs.(*ChapterSweeper).run".
func shortFunctionName(name string) string {
	return name[strings.LastIndex(name, "/")+1:]
}
