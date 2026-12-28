package control

import (
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestDatabasePoolStatsReportsEachDistinctPool(t *testing.T) {
	open := func() *sql.DB {
		conn, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	prevDB, prevBg, prevLive, prevInv := db, bgDB, livePool, invDB
	t.Cleanup(func() { db, bgDB, livePool, invDB = prevDB, prevBg, prevLive, prevInv })

	db, bgDB, livePool, invDB = open(), open(), open(), open()
	db.SetMaxOpenConns(15)
	bgDB.SetMaxOpenConns(4)
	livePool.SetMaxOpenConns(3)
	invDB.SetMaxOpenConns(3)
	got := DatabasePoolStats()
	want := map[string]int{"foreground": 15, "background": 4, "live": 3, "inventory": 3}
	if len(got) != len(want) {
		t.Fatalf("pools = %+v, want foreground, background, live and inventory", got)
	}
	for _, p := range got {
		if want[p.Name] != p.MaxOpen {
			t.Fatalf("pool %s max_open = %d, want %d", p.Name, p.MaxOpen, want[p.Name])
		}
	}

	// A process without separate pools reports the shared one once.
	bgDB, livePool, invDB = nil, nil, nil
	if got := DatabasePoolStats(); len(got) != 1 || got[0].Name != "foreground" {
		t.Fatalf("pools with one shared pool = %+v, want only foreground", got)
	}
}
