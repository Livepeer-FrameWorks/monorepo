package handlers

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// LedgerCursorLag exports the wall-clock age of the last ledger rebuild cursor
// this replica read, computed at scrape time. A replica that stops reading
// (a rebuild chunk hung on ClickHouse, a failing cursor query) therefore keeps
// reporting an age that grows with the stall instead of the age it saw at its
// last read. The cursor only moves forward, so the youngest age across
// replicas is the age of the shared cursor.
type LedgerCursorLag struct {
	desc *prometheus.Desc
	now  func() time.Time

	mu      sync.Mutex
	cursors map[string]time.Time
}

func NewLedgerCursorLag() *LedgerCursorLag {
	return &LedgerCursorLag{
		desc:    prometheus.NewDesc("periscope_ingest_ledger_rebuild_cursor_lag_seconds", "Wall-clock age, at scrape time, of the ledger rebuild cursor this replica last read", []string{"ledger"}, nil),
		now:     time.Now,
		cursors: make(map[string]time.Time),
	}
}

// Observe records the cursor a read returned for ledger.
func (l *LedgerCursorLag) Observe(ledger string, cursor time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cursors[ledger] = cursor
}

func (l *LedgerCursorLag) Describe(ch chan<- *prometheus.Desc) {
	ch <- l.desc
}

func (l *LedgerCursorLag) Collect(ch chan<- prometheus.Metric) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for ledger, cursor := range l.cursors {
		lag := max(now.Sub(cursor).Seconds(), 0)
		ch <- prometheus.MustNewConstMetric(l.desc, prometheus.GaugeValue, lag, ledger)
	}
}
