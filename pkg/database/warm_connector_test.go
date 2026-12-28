package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	liveQuery        = "SELECT live"
	jobQuery         = "SELECT job"
	coldQueryTime    = 400 * time.Millisecond
	liveReadDeadline = 200 * time.Millisecond
)

// coldServer is a database whose connections run each query slowly the first
// time and at once after that, and close when a caller's deadline cuts a query
// off.
type coldServer struct {
	open, peak atomic.Int64
	hold       atomic.Pointer[chan struct{}]
}

func (s *coldServer) Driver() driver.Driver { return nil }

func (s *coldServer) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	open := s.open.Add(1)
	for peak := s.peak.Load(); open > peak && !s.peak.CompareAndSwap(peak, open); peak = s.peak.Load() {
	}
	return &coldConn{server: s, ran: map[string]bool{}}, nil
}

type coldConn struct {
	server *coldServer
	ran    map[string]bool
	closed bool
}

func (c *coldConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !c.ran[query] {
		select {
		case <-time.After(coldQueryTime):
			c.ran[query] = true
		case <-ctx.Done():
			_ = c.Close()
			return nil, ctx.Err()
		}
	}
	if hold := c.server.hold.Load(); hold != nil && query == jobQuery {
		<-*hold
	}
	return &burstRows{}, nil
}

func (c *coldConn) Close() error {
	if !c.closed {
		c.closed = true
		c.server.open.Add(-1)
	}
	return nil
}

func (c *coldConn) ResetSession(context.Context) error {
	if c.closed {
		return driver.ErrBadConn
	}
	return nil
}
func (c *coldConn) IsValid() bool                            { return !c.closed }
func (c *coldConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c *coldConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("not supported") }
func (c *coldConn) Begin() (driver.Tx, error)                { return nil, errors.New("not supported") }
func (c *coldConn) PrepareContext(context.Context, string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}
func (c *coldConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, errors.New("not supported")
}
func (c *coldConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, errors.New("not supported")
}

func runQuery(ctx context.Context, db *sql.DB, query string) error {
	var v int
	return db.QueryRowContext(ctx, query).Scan(&v)
}

// Periodic jobs that start in the same second take every warm connection at
// once. A live read with a short deadline in that second, and in the seconds
// after it while the jobs' connections are on top of the pool, still gets a
// connection that has run its query before.
func TestLiveReadIsNeverFirstOnAColdConnection(t *testing.T) {
	server := &coldServer{}
	cfg := DefaultConfig()
	cfg.Warm = func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) }
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
	if err := runQuery(t.Context(), db, liveQuery); err != nil {
		t.Fatal(err)
	}
	ready()
	time.Sleep(3 * coldQueryTime)

	failed := 0
	read := func() {
		ctx, cancel := context.WithTimeout(t.Context(), liveReadDeadline)
		defer cancel()
		if err := runQuery(ctx, db, liveQuery); err != nil {
			failed++
		}
	}
	for range 3 {
		hold := make(chan struct{})
		server.hold.Store(&hold)
		var jobs sync.WaitGroup
		for range 7 {
			jobs.Go(func() { _ = runQuery(context.Background(), db, jobQuery) })
		}
		time.Sleep(3 * coldQueryTime)
		read()
		server.hold.Store(nil)
		close(hold)
		jobs.Wait()
		read()
		read()
	}
	if failed != 0 {
		t.Fatalf("%d of 9 live reads ran out of time on a connection that never ran their query", failed)
	}
}

func TestWarmPoolStaysInsideItsConnectionBudget(t *testing.T) {
	server := &coldServer{}
	cfg := DefaultConfig()
	cfg.MaxOpenConns, cfg.MaxIdleConns = 4, 4
	cfg.Warm = func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) }
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	ready()
	var callers sync.WaitGroup
	for range 40 {
		callers.Go(func() { _ = runQuery(context.Background(), db, jobQuery) })
	}
	callers.Wait()
	time.Sleep(3 * coldQueryTime)
	if peak := server.peak.Load(); peak != 4 {
		t.Fatalf("the pool and its standby had %d connections open; want the configured 4", peak)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if open := server.open.Load(); open != 0 {
		t.Fatalf("%d connections left open after the pool closed", open)
	}
}

// Warming is an optimisation: a warm-up the database refuses leaves a working
// pool.
func TestRefusedWarmUpLeavesTheConnectionUsable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Warm = func(context.Context, *sql.DB) error { return errors.New("relation does not exist") }
	db, ready := openPool(&coldServer{}, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
	ready()
	if err := runQuery(t.Context(), db, liveQuery); err != nil {
		t.Fatal(err)
	}
}
