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
	open, peak, opened atomic.Int64
	hold               atomic.Pointer[chan struct{}]
}

func (s *coldServer) Driver() driver.Driver { return nil }

func (s *coldServer) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.opened.Add(1)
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

// Periodic jobs start in the same second and take one connection each. A live
// read with a short deadline in that second, and in the seconds after it, still
// gets a connection that has run its query before: its pool is its own.
func TestLiveReadIsNeverFirstOnAColdConnection(t *testing.T) {
	server := &coldServer{}
	jobsConfig, cfg := AdmissionPoolConfigs(func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) })
	jobsDB, _ := openPool(server, jobsConfig, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = jobsDB.Close() })
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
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
			jobs.Go(func() { _ = runQuery(context.Background(), jobsDB, jobQuery) })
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

// Reads that run out of time while the pool's first connections warm do not
// cost those connections: the reads after them find them warm.
func TestCallersDeadlineDoesNotEndWarming(t *testing.T) {
	server := &coldServer{}
	cfg := DefaultConfig()
	cfg.MaxOpenConns, cfg.MaxIdleConns = 3, 3
	cfg.Warm = func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) }
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
	ready()
	burst := func() (failed int64) {
		var failures atomic.Int64
		var reads sync.WaitGroup
		for range 6 {
			reads.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), coldQueryTime/4)
				defer cancel()
				if runQuery(ctx, db, liveQuery) != nil {
					failures.Add(1)
				}
			})
		}
		reads.Wait()
		return failures.Load()
	}
	if failed := burst(); failed != 6 {
		t.Fatalf("%d of 6 reads failed on a pool that is still warming, want all", failed)
	}
	time.Sleep(coldQueryTime)
	if failed := burst(); failed != 0 {
		t.Fatalf("%d of 6 reads failed after the pool had time to warm", failed)
	}
	if opened := server.opened.Load(); opened != 3 {
		t.Fatalf("opened %d connections, want the pool's 3 once", opened)
	}
}

// The checks at startup have a shorter deadline than warming can take.
func TestStartupChecksDoNotWaitForWarming(t *testing.T) {
	server := &coldServer{}
	cfg := DefaultConfig()
	cfg.Warm = func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) }
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), coldQueryTime/4)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("the startup ping waited for warming: %v", err)
	}
	ready()
	time.Sleep(2 * coldQueryTime)
	read, stop := context.WithTimeout(t.Context(), coldQueryTime/4)
	defer stop()
	if err := runQuery(read, db, liveQuery); err != nil {
		t.Fatalf("a read got the cold connection of the startup checks: %v", err)
	}
}

// A connection that ends is replaced by one that is already warm.
func TestBrokenWarmConnectionIsReplacedWithoutAWait(t *testing.T) {
	server := &coldServer{}
	cfg := DefaultConfig()
	cfg.MaxOpenConns, cfg.MaxIdleConns = 3, 3
	cfg.Warm = func(ctx context.Context, db *sql.DB) error { return runQuery(ctx, db, liveQuery) }
	db, ready := openPool(server, cfg, newConnectionHolds("", ""), logging.NewLogger())
	t.Cleanup(func() { _ = db.Close() })
	ready()
	time.Sleep(2 * coldQueryTime)
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), coldQueryTime/4)
		if err := runQuery(ctx, db, jobQuery); err == nil {
			t.Fatal("a cold query met a short deadline")
		}
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), coldQueryTime/4)
		if err := runQuery(ctx, db, liveQuery); err != nil {
			t.Fatalf("the read after a broken connection: %v", err)
		}
		cancel()
		time.Sleep(2 * coldQueryTime)
	}
	if peak := server.peak.Load(); peak > 3 {
		t.Fatalf("%d connections open at once, want at most 3", peak)
	}
}

func TestAdmissionPoolConfigsSplitTheWholeBudget(t *testing.T) {
	primary, admission := AdmissionPoolConfigs(func(context.Context, *sql.DB) error { return nil })
	if got, want := primary.MaxOpenConns+admission.MaxOpenConns, DefaultConfig().MaxOpenConns; got != want {
		t.Fatalf("primary+admission MaxOpenConns = %d, want DefaultConfig's %d", got, want)
	}
	if admission.Warm == nil || primary.Warm != nil || admission.Pool != PoolAdmission || admission.MaxIdleConns != admission.MaxOpenConns || primary.MaxIdleConns != primary.MaxOpenConns {
		t.Fatalf("pools = %+v and %+v", primary, admission)
	}
}
