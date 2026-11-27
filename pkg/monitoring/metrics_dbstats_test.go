package monitoring

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

type noopDriver struct{}

func (noopDriver) Open(string) (driver.Conn, error) { return nil, errors.New("not supported") }

func init() { sql.Register("monitoring-noop", noopDriver{}) }

func openNoopDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("monitoring-noop", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A service with two pools registers both under the same metric names,
// told apart by the pool label.
func TestRegisterDBStatsLabelsEachPool(t *testing.T) {
	reg := prometheus.NewRegistry()
	mc := NewMetricsCollectorWithRegistry("foghorn", "test", "test", reg)
	foreground, background := openNoopDB(t), openNoopDB(t)
	foreground.SetMaxOpenConns(17)

	mc.RegisterDBStats(
		DBPool{Name: DBPoolForeground, DB: foreground},
		DBPool{Name: DBPoolBackground, DB: background},
	)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	want := map[string]bool{
		"foghorn_db_open_connections":            true,
		"foghorn_db_in_use_connections":          true,
		"foghorn_db_idle_connections":            true,
		"foghorn_db_wait_count_total":            true,
		"foghorn_db_wait_duration_seconds_total": true,
	}
	for _, family := range families {
		if !want[family.GetName()] {
			continue
		}
		delete(want, family.GetName())
		pools := map[string]bool{}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "pool" {
					pools[label.GetValue()] = true
				}
			}
		}
		if len(family.GetMetric()) != 2 || !pools[DBPoolForeground] || !pools[DBPoolBackground] {
			t.Fatalf("%s series pools = %v over %d series, want foreground and background", family.GetName(), pools, len(family.GetMetric()))
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing metric families: %v", want)
	}
}

func TestRegisterDBStatsSkipsNilPool(t *testing.T) {
	reg := prometheus.NewRegistry()
	mc := NewMetricsCollectorWithRegistry("purser", "test", "test", reg)
	mc.RegisterDBStats(DBPool{Name: DBPoolPrimary, DB: nil})
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() == "purser_db_open_connections" {
			t.Fatal("nil pool registered stats")
		}
	}
}
