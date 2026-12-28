package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/yugabyte/pgx/v5/stdlib"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	// standbyOpenTimeout bounds opening and warming one connection.
	standbyOpenTimeout = 30 * time.Second
	// A ready connection that cannot be opened is tried again after standbyRetryMin,
	// doubling up to standbyRetryMax.
	standbyRetryMin = time.Second
	standbyRetryMax = 30 * time.Second
)

// warmConnector gives a pool connections whose backend already ran the queries
// in warm. Connections are opened and warmed beside the callers: a caller that
// needs one takes a ready one, or waits for the next that gets ready. A caller
// that stops waiting ends neither the opening nor the warming of a connection;
// the next caller gets it. One ready connection is kept beside the pool, so a
// connection that retires or breaks is replaced without a wait.
//
// Ready connections count against the database's connections, so the pool that
// has them opens one connection fewer.
//
// Until start, callers get connections that are not warmed: a service checks
// its database at startup with a short deadline, which warming on a slow link
// can exceed.
type warmConnector struct {
	driver.Connector
	warm   func(context.Context, *sql.DB) error
	logger logging.Logger
	// renewAfter replaces a ready connection nobody took before it reaches the
	// end of its own lifetime; zero keeps it.
	renewAfter time.Duration
	// size is how many connections start opens: all the pool may have and the
	// ready one beside them.
	size int

	mu      sync.Mutex
	ctx     context.Context
	stop    context.CancelFunc
	ready   []*readyConn
	waiting []chan openedConn
	opening int
	// retry is the delay before a ready connection is tried again after an
	// open failed; zero after one that succeeded.
	retry   time.Duration
	retryAt *time.Timer
	openers sync.WaitGroup
}

type readyConn struct {
	conn  driver.Conn
	renew *time.Timer
}

type openedConn struct {
	conn driver.Conn
	err  error
}

func newWarmConnector(inner driver.Connector, cfg Config, logger logging.Logger) *warmConnector {
	return &warmConnector{
		Connector: inner, warm: cfg.Warm, logger: logger, size: cfg.MaxOpenConns,
		// The last quarter of ConnMaxLifetime is where connections retire (connectionLifetime).
		renewAfter: cfg.ConnMaxLifetime - cfg.ConnMaxLifetime/4,
	}
}

func (c *warmConnector) Connect(ctx context.Context) (driver.Conn, error) {
	for {
		c.mu.Lock()
		if c.ctx == nil {
			c.mu.Unlock()
			return c.Connector.Connect(ctx)
		}
		if c.ctx.Err() != nil {
			c.mu.Unlock()
			return nil, errWarmConnectorClosed
		}
		if len(c.ready) > 0 {
			next := c.ready[0]
			c.ready = c.ready[1:]
			c.openMissingLocked()
			c.mu.Unlock()
			if next.renew != nil {
				next.renew.Stop()
			}
			resetter, ok := next.conn.(driver.SessionResetter)
			if !ok || resetter.ResetSession(ctx) == nil {
				return next.conn, nil
			}
			_ = next.conn.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			continue
		}
		waiter := make(chan openedConn, 1)
		c.waiting = append(c.waiting, waiter)
		c.openMissingLocked()
		c.mu.Unlock()
		select {
		case opened := <-waiter:
			return opened.conn, opened.err
		case <-ctx.Done():
			c.leave(waiter)
			return nil, ctx.Err()
		}
	}
}

var errWarmConnectorClosed = errors.New("the database pool is closed")

// leave ends a caller's wait. A connection that reached it meanwhile goes to
// the next caller.
func (c *warmConnector) leave(waiter chan openedConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.Index(c.waiting, waiter); i >= 0 {
		c.waiting = slices.Delete(c.waiting, i, i+1)
		return
	}
	if opened := <-waiter; opened.conn != nil {
		c.offerLocked(opened.conn)
	}
}

// openMissingLocked opens connections until there is one for every waiting
// caller and a ready one beside them.
func (c *warmConnector) openMissingLocked() {
	for c.ctx.Err() == nil && len(c.ready)+c.opening < 1+len(c.waiting) {
		// Without a caller the ready connection waits out the retry delay.
		if len(c.waiting) <= len(c.ready)+c.opening && c.retryAt != nil {
			return
		}
		c.openOneLocked()
	}
}

func (c *warmConnector) openOneLocked() {
	c.opening++
	c.openers.Go(func() {
		ctx, cancel := context.WithTimeout(c.ctx, standbyOpenTimeout)
		defer cancel()
		conn, err := c.open(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.opening--
		if err == nil {
			c.retry = 0
			c.offerLocked(conn)
			return
		}
		if c.ctx.Err() != nil {
			return
		}
		c.failLocked(err)
	})
}

// offerLocked gives a warm connection to the caller that waited longest, or
// keeps it ready.
func (c *warmConnector) offerLocked(conn driver.Conn) {
	if c.ctx.Err() != nil {
		_ = conn.Close()
		return
	}
	if len(c.waiting) > 0 {
		waiter := c.waiting[0]
		c.waiting = c.waiting[1:]
		waiter <- openedConn{conn: conn}
		return
	}
	next := &readyConn{conn: conn}
	if c.renewAfter > 0 {
		next.renew = time.AfterFunc(c.renewAfter, func() { c.renewReady(next) })
	}
	c.ready = append(c.ready, next)
}

func (c *warmConnector) renewReady(old *readyConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.Index(c.ready, old)
	if i < 0 {
		return
	}
	c.ready = slices.Delete(c.ready, i, i+1)
	_ = old.conn.Close()
	c.openMissingLocked()
}

// failLocked tells the caller that waited longest why it gets no connection and
// tries again for the others, at once for callers and after a delay for the
// ready connection.
func (c *warmConnector) failLocked(err error) {
	if len(c.waiting) > 0 {
		waiter := c.waiting[0]
		c.waiting = c.waiting[1:]
		waiter <- openedConn{err: err}
	}
	if c.retryAt == nil {
		c.retry = min(max(c.retry*2, standbyRetryMin), standbyRetryMax)
		c.logger.WithError(err).WithField("retry_in", c.retry.String()).Warn("Opening a warm database connection failed")
		c.retryAt = time.AfterFunc(c.retry, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.retryAt = nil
			c.openMissingLocked()
		})
	}
	c.openMissingLocked()
}

// open opens a connection and warms it. Warming that fails on a usable
// connection costs only the warmth, so the connection is still returned.
func (c *warmConnector) open(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	lendable, ok := conn.(lendableConn)
	if !ok {
		return conn, nil
	}
	lent := sql.OpenDB(&lentConnector{conn: lendable, driver: c.Driver()})
	warmErr := c.warm(ctx, lent)
	_ = lent.Close()
	if warmErr == nil {
		return conn, nil
	}
	if ctx.Err() != nil || !connUsable(conn) {
		_ = conn.Close()
		return nil, warmErr
	}
	c.logger.WithError(warmErr).Warn("Warming a new database connection failed; using it cold")
	return conn, nil
}

func connUsable(conn driver.Conn) bool {
	if pgxConn, ok := conn.(*stdlib.Conn); ok {
		return !pgxConn.Conn().IsClosed()
	}
	if validator, ok := conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

// start opens the pool's connections and begins handing out only warm ones.
// Connect calls it once the database answered and has the service's schema.
func (c *warmConnector) start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctx, c.stop = context.WithCancel(context.Background())
	for range c.size {
		c.openOneLocked()
	}
}

// Close stops opening connections and closes the ready ones; database/sql calls
// it when the pool closes.
func (c *warmConnector) Close() error {
	c.mu.Lock()
	if c.stop != nil {
		c.stop()
	}
	if c.retryAt != nil {
		c.retryAt.Stop()
	}
	for _, waiter := range c.waiting {
		waiter <- openedConn{err: errWarmConnectorClosed}
	}
	c.waiting = nil
	for _, unused := range c.ready {
		if unused.renew != nil {
			unused.renew.Stop()
		}
		_ = unused.conn.Close()
	}
	c.ready = nil
	c.mu.Unlock()
	c.openers.Wait()
	return closeConnector(c.Connector)
}

func closeConnector(connector driver.Connector) error {
	if closer, ok := connector.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// lendableConn is what a lent connection must offer to run queries like a pool
// connection does.
type lendableConn interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.NamedValueChecker
	driver.SessionResetter
}

// lentConnector hands out one connection it does not own, once, so a function
// that takes a *sql.DB runs on exactly that connection.
type lentConnector struct {
	conn   lendableConn
	driver driver.Driver
}

func (l *lentConnector) Connect(context.Context) (driver.Conn, error) {
	if l.conn == nil {
		return nil, errors.New("the lent database connection failed")
	}
	conn := lentConn{l.conn}
	l.conn = nil
	return conn, nil
}

func (l *lentConnector) Driver() driver.Driver { return l.driver }

type lentConn struct{ lendableConn }

// Close leaves the connection to its owner.
func (lentConn) Close() error { return nil }
