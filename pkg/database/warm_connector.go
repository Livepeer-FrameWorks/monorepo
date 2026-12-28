package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/yugabyte/pgx/v5/stdlib"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	// standbyOpenTimeout bounds opening and warming one standby connection.
	standbyOpenTimeout = 30 * time.Second
	// A standby that cannot be opened is tried again after standbyRetryMin,
	// doubling up to standbyRetryMax.
	standbyRetryMin = time.Second
	standbyRetryMax = 30 * time.Second
)

// warmConnector gives a pool connections whose backend already ran the queries
// in warm. It keeps one such connection open beside the pool: a caller that
// needs a new connection takes it without waiting for the open, and the next one
// is opened outside any request. A caller that finds no standby opens and warms
// its own connection.
//
// The standby counts against the database's connections, so the pool that has
// it opens one connection fewer.
type warmConnector struct {
	driver.Connector
	warm   func(context.Context, *sql.DB) error
	logger logging.Logger
	// renewAfter replaces a standby nobody took before it reaches the end of
	// its own lifetime; zero keeps it.
	renewAfter time.Duration

	mu      sync.Mutex
	standby driver.Conn
	taken   chan struct{}
	stop    context.CancelFunc
	stopped chan struct{}
}

func newWarmConnector(inner driver.Connector, cfg Config, logger logging.Logger) *warmConnector {
	return &warmConnector{
		Connector: inner, warm: cfg.Warm, logger: logger,
		// The last quarter of ConnMaxLifetime is where connections retire (connectionLifetime).
		renewAfter: cfg.ConnMaxLifetime - cfg.ConnMaxLifetime/4,
		taken:      make(chan struct{}, 1),
	}
}

func (c *warmConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if conn := c.takeStandby(); conn != nil {
		resetter, ok := conn.(driver.SessionResetter)
		if !ok || resetter.ResetSession(ctx) == nil {
			return conn, nil
		}
		_ = conn.Close()
	}
	return c.open(ctx)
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

// takeStandby removes the standby and has the keeper open the next one.
func (c *warmConnector) takeStandby() driver.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn := c.standby
	c.standby = nil
	if conn != nil {
		c.taken <- struct{}{}
	}
	return conn
}

// start begins keeping the standby. Connect calls it once the database answered
// and has the service's schema.
func (c *warmConnector) start() {
	ctx, stop := context.WithCancel(context.Background())
	c.mu.Lock()
	c.stop, c.stopped = stop, make(chan struct{})
	c.mu.Unlock()
	go c.keepStandby(ctx, c.stopped)
}

func (c *warmConnector) keepStandby(ctx context.Context, stopped chan<- struct{}) {
	defer close(stopped)
	retry := standbyRetryMin
	for ctx.Err() == nil {
		openCtx, cancel := context.WithTimeout(ctx, standbyOpenTimeout)
		conn, err := c.open(openCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.logger.WithError(err).WithField("retry_in", retry.String()).Warn("Opening a standby database connection failed")
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
			retry = min(retry*2, standbyRetryMax)
			continue
		}
		retry = standbyRetryMin
		c.mu.Lock()
		c.standby = conn
		c.mu.Unlock()
		var renew <-chan time.Time
		if c.renewAfter > 0 {
			renew = time.After(c.renewAfter)
		}
		select {
		case <-c.taken:
			continue
		case <-renew:
		case <-ctx.Done():
		}
		if unused := c.takeStandby(); unused != nil {
			_ = unused.Close()
		}
		// Either this take or a caller's just before it left the signal.
		<-c.taken
	}
}

// Close stops keeping the standby and closes it; database/sql calls it when the
// pool closes.
func (c *warmConnector) Close() error {
	c.mu.Lock()
	stop, stopped := c.stop, c.stopped
	c.stop = nil
	c.mu.Unlock()
	if stop != nil {
		stop()
		<-stopped
	}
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
