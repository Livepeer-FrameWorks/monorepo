package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// burstDriver counts opened connections and holds every query until the
// whole burst is in flight, so a burst occupies one connection per caller.
type burstDriver struct {
	opens   atomic.Int64
	barrier *sync.WaitGroup
}

func (d *burstDriver) Open(string) (driver.Conn, error) {
	d.opens.Add(1)
	return &burstConn{driver: d}, nil
}

type burstConn struct{ driver *burstDriver }

func (c *burstConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *burstConn) Close() error                        { return nil }
func (c *burstConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (c *burstConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.driver.barrier.Done()
	c.driver.barrier.Wait()
	return &burstRows{}, nil
}

type burstRows struct{ done bool }

func (r *burstRows) Columns() []string { return []string{"v"} }
func (r *burstRows) Close() error      { return nil }
func (r *burstRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

type burstConnector struct{ driver *burstDriver }

func (c burstConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open("") }
func (c burstConnector) Driver() driver.Driver                        { return c.driver }

// A new YSQL connection pays for a backend start and a cold catalog cache: its
// first query on a table costs far more than the same query on a warm
// connection. A pool that closes the connections a burst opened makes the next
// burst of the same size pay that again for every caller.
func TestDefaultPoolKeepsConnectionsABurstOpened(t *testing.T) {
	cfg := DefaultConfig()
	burst := cfg.MaxOpenConns
	drv := &burstDriver{}
	db := sql.OpenDB(burstConnector{driver: drv})
	t.Cleanup(func() { _ = db.Close() })
	configurePool(db, cfg)

	runBurst := func() {
		var barrier sync.WaitGroup
		barrier.Add(burst)
		drv.barrier = &barrier
		var callers sync.WaitGroup
		for range burst {
			callers.Add(1)
			go func() {
				defer callers.Done()
				var v int
				if err := db.QueryRowContext(context.Background(), "SELECT 1").Scan(&v); err != nil {
					t.Errorf("query: %v", err)
				}
			}()
		}
		callers.Wait()
	}

	runBurst()
	opened := drv.opens.Load()
	if opened != int64(burst) {
		t.Fatalf("first burst of %d opened %d connections", burst, opened)
	}
	runBurst()
	if reopened := drv.opens.Load() - opened; reopened != 0 {
		t.Fatalf("second burst of %d opened %d new connections; the pool closed connections the first burst left idle (MaxIdleClosed=%d)",
			burst, reopened, db.Stats().MaxIdleClosed)
	}
}

// Connections a burst opened together retire spread over the last quarter of ConnMaxLifetime, never after it.
func TestConnectionLifetimeSpreadsRetirementWithinTheLastQuarter(t *testing.T) {
	maxLifetime := DefaultConfig().ConnMaxLifetime
	t.Cleanup(func() { connectionLifetimeJitter = rand.Float64 })
	for _, fraction := range []float64{0, 0.5, 0.999999} {
		connectionLifetimeJitter = func() float64 { return fraction }
		got := connectionLifetime(maxLifetime)
		if got > maxLifetime || got <= maxLifetime*3/4 {
			t.Errorf("jitter %v: lifetime %s outside (%s, %s]", fraction, got, maxLifetime*3/4, maxLifetime)
		}
	}
	connectionLifetimeJitter = rand.Float64
	seen := map[time.Duration]bool{}
	for range 32 {
		seen[connectionLifetime(maxLifetime)] = true
	}
	if len(seen) < 2 {
		t.Fatalf("32 connections drew %d distinct lifetimes", len(seen))
	}
	if got := connectionLifetime(0); got != 0 {
		t.Fatalf("unlimited lifetime became %s", got)
	}
}

func TestBulkheadConfigsSplitDefaultBudget(t *testing.T) {
	base := DefaultConfig()
	foreground, background, inventory := BulkheadConfigs()
	live := LivePoolConfig()
	if got := foreground.MaxOpenConns + background.MaxOpenConns + live.MaxOpenConns + inventory.MaxOpenConns; got != base.MaxOpenConns {
		t.Fatalf("foreground+background+live+inventory MaxOpenConns = %d, want DefaultConfig's %d", got, base.MaxOpenConns)
	}
	if foreground.MaxOpenConns != 15 || background.MaxOpenConns != 4 || live.MaxOpenConns != 3 || inventory.MaxOpenConns != 3 {
		t.Fatalf("split = %d/%d/%d/%d, want 15/4/3/3", foreground.MaxOpenConns, background.MaxOpenConns, live.MaxOpenConns, inventory.MaxOpenConns)
	}
	for name, cfg := range map[string]Config{"foreground": foreground, "background": background, "live": live, "inventory": inventory} {
		if cfg.MaxIdleConns != cfg.MaxOpenConns {
			t.Fatalf("%s MaxIdleConns = %d, want MaxOpenConns %d so the pool stays warm", name, cfg.MaxIdleConns, cfg.MaxOpenConns)
		}
		if cfg.ConnMaxLifetime != base.ConnMaxLifetime || cfg.ConnMaxIdleTime != base.ConnMaxIdleTime || cfg.PingTimeout != base.PingTimeout {
			t.Fatalf("%s lifetimes = %+v, want DefaultConfig's %+v", name, cfg, base)
		}
	}
}

func TestTwoPoolConfigsSplitTheWholeBudget(t *testing.T) {
	foreground, background := TwoPoolConfigs()
	if got, want := foreground.MaxOpenConns+background.MaxOpenConns, DefaultConfig().MaxOpenConns; got != want {
		t.Fatalf("foreground+background MaxOpenConns = %d, want DefaultConfig's %d", got, want)
	}
	if foreground.Pool != PoolForeground || background.Pool != PoolBackground || background.MaxIdleConns != background.MaxOpenConns {
		t.Fatalf("pools = %+v and %+v", foreground, background)
	}
}

// Background work that holds every background connection must not make a
// foreground caller wait for one.
func TestBulkheadBackgroundSaturationLeavesForegroundAvailable(t *testing.T) {
	foregroundCfg, backgroundCfg, _ := BulkheadConfigs()
	open := func(cfg Config) *sql.DB {
		db := sql.OpenDB(burstConnector{driver: &burstDriver{}})
		t.Cleanup(func() { _ = db.Close() })
		configurePool(db, cfg)
		return db
	}
	foreground := open(foregroundCfg)
	background := open(backgroundCfg)

	ctx := context.Background()
	for range backgroundCfg.MaxOpenConns {
		conn, err := background.Conn(ctx)
		if err != nil {
			t.Fatalf("reserve background connection: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}

	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if conn, err := background.Conn(waitCtx); err == nil {
		_ = conn.Close()
		t.Fatal("background pool handed out a connection beyond its MaxOpenConns")
	}

	fgCtx, fgCancel := context.WithTimeout(ctx, time.Second)
	defer fgCancel()
	conn, err := foreground.Conn(fgCtx)
	if err != nil {
		t.Fatalf("foreground connection while background is saturated: %v", err)
	}
	_ = conn.Close()
}
