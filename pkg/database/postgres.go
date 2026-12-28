package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/yugabyte/pgx/v5"
	// YugabyteDB smart driver registered under the database/sql name "pgx".
	// It provides cluster-aware connection load balancing + failover across
	// tservers (load_balance=true + multi-host DSN); see pkg/database/errors.go
	// and arrays.go for the driver-portability helpers the swap requires.
	"github.com/yugabyte/pgx/v5/stdlib"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// PostgresConn represents a PostgreSQL database connection
type PostgresConn = *sql.DB

// ErrNoRows is returned when a query returns no rows
var ErrNoRows = sql.ErrNoRows

// Config holds database configuration
type Config struct {
	URL string
	// ServiceName selects the binary's executable schema capability contract.
	// Empty is supported for generic tooling and tests that do not own a schema.
	ServiceName string
	// Pool names the pool in the connection-hold metrics; empty is PoolPrimary.
	Pool            string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	// ConnMaxIdleTime recycles idle connections. With the smart driver,
	// failover is connection-level: recycling is what rebalances the pool
	// across tservers after a node fails/recovers/joins, and bounds how long a
	// connection to a degraded node lingers in the pool.
	ConnMaxIdleTime time.Duration
	// PingTimeout bounds the startup connectivity probe. Zero uses
	// defaultPingTimeout so a hung node fails fast instead of blocking startup.
	PingTimeout time.Duration
	// Warm runs the pool's deadline-bound queries on every connection before a
	// caller gets it, and has the pool open its connections beside the callers
	// and keep one ready (warmConnector), which counts toward MaxOpenConns.
	// The *sql.DB it gets is that one connection.
	Warm func(context.Context, *sql.DB) error
}

const (
	mustConnectTimeout      = 60 * time.Second
	mustConnectInitialDelay = 500 * time.Millisecond
	mustConnectMaxDelay     = 5 * time.Second

	defaultPingTimeout = 5 * time.Second
)

type postgresContractTracer struct {
	service string
}

func (t postgresContractTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (t postgresContractTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	ObserveDatabaseError(t.service, EnginePostgres, data.Err, false)
}

// DefaultConfig returns default database configuration.
//
// A new YSQL connection starts a backend with a cold catalog cache, and its
// first query on a relation loads that relation's catalog entries one read at a
// time from the master leader: the Purser admission read issues 638 such reads
// on a fresh backend, about 140 ms on a three-node cluster with sub-millisecond
// links and 1.5 s at a 2 ms round trip, against 3 to 16 ms once warm
// (make measure-yugabyte-connection-warmth). Every connection the pool closes
// makes some later request pay that again, so connections live long:
// MaxIdleConns equals MaxOpenConns, so the pool keeps what a burst opened, and
// a connection retires only after ConnMaxIdleTime unused or near
// ConnMaxLifetime. A connection to a tserver that died is still replaced at
// once: database/sql discards a connection whose query fails at the
// transport or is cut off by its context (validatingConn), the driver pings
// a connection reused after more than a second idle and discards it when the
// ping fails, and TCP keepalive (clientKeepAlive) closes an idle one whose
// host stopped answering.
func DefaultConfig() Config {
	return Config{
		MaxOpenConns:    25,
		MaxIdleConns:    25,
		ConnMaxLifetime: 60 * time.Minute,
		ConnMaxIdleTime: 30 * time.Minute,
		PingTimeout:     defaultPingTimeout,
	}
}

// The shares of DefaultConfig's connections that BulkheadConfigs and
// LivePoolConfig give the background, live and inventory pools; the foreground
// pool keeps the rest.
const (
	backgroundPoolConns = 4
	livePoolConns       = 3
	inventoryPoolConns  = 3
	// AdmissionPoolConfigs' share: two connections in use and one ready to
	// replace either.
	admissionPoolConns = 3
)

// Pool names, matching the pool label of the services' connection-pool stats.
const (
	PoolPrimary    = "primary"
	PoolForeground = "foreground"
	PoolBackground = "background"
	PoolLive       = "live"
	PoolInventory  = "inventory"
	PoolAdmission  = "admission"
)

// BulkheadConfigs splits DefaultConfig's connection budget into three pools:
// foreground for request paths, background for periodic jobs, outbox drains
// and recovery loops, and inventory for node inventory persistence, whose
// presence refresh keeps origin copies live for relay and federation. Work
// that holds every connection of one pool makes only work on that pool wait.
// Each pool keeps DefaultConfig's warm-connection settings (MaxIdleConns
// equals MaxOpenConns), and together with LivePoolConfig's pool they open at
// most DefaultConfig's MaxOpenConns against the database.
func BulkheadConfigs() (foreground, background, inventory Config) {
	foreground = DefaultConfig()
	background = DefaultConfig()
	inventory = DefaultConfig()
	foreground.MaxOpenConns -= backgroundPoolConns + livePoolConns + inventoryPoolConns
	foreground.MaxIdleConns = foreground.MaxOpenConns
	background.MaxOpenConns = backgroundPoolConns
	background.MaxIdleConns = backgroundPoolConns
	inventory.MaxOpenConns = inventoryPoolConns
	inventory.MaxIdleConns = inventoryPoolConns
	foreground.Pool = PoolForeground
	background.Pool = PoolBackground
	inventory.Pool = PoolInventory
	return foreground, background, inventory
}

// LivePoolConfig is the fourth pool of BulkheadConfigs' split, for database
// work of live streams that runs outside the request paths. Periodic jobs must
// not use it.
func LivePoolConfig() Config {
	live := DefaultConfig()
	live.MaxOpenConns = livePoolConns
	live.MaxIdleConns = livePoolConns
	live.Pool = PoolLive
	return live
}

// TwoPoolConfigs splits DefaultConfig's connection budget into a foreground pool
// for request paths and a background pool for workers, for a service without the
// live and inventory work BulkheadConfigs and LivePoolConfig separate: the
// background pool gets those shares too.
func TwoPoolConfigs() (foreground, background Config) {
	foreground, background, inventory := BulkheadConfigs()
	background.MaxOpenConns += LivePoolConfig().MaxOpenConns + inventory.MaxOpenConns
	background.MaxIdleConns = background.MaxOpenConns
	return foreground, background
}

// AdmissionPoolConfigs splits DefaultConfig's connection budget into a pool for
// everything a service does and a small pool whose connections only ever run
// admission reads. Those reads have a deadline shorter than a backend's first
// use of their tables, so every connection of that pool runs warm first, and no
// other work can take them or leave a cold one behind.
func AdmissionPoolConfigs(warm func(context.Context, *sql.DB) error) (primary, admission Config) {
	primary, admission = DefaultConfig(), DefaultConfig()
	primary.MaxOpenConns -= admissionPoolConns
	primary.MaxIdleConns = primary.MaxOpenConns
	admission.MaxOpenConns = admissionPoolConns
	admission.MaxIdleConns = admissionPoolConns
	admission.Pool = PoolAdmission
	admission.Warm = warm
	return primary, admission
}

// openPool opens a pool over connector. The returned function is called once the
// database is known to answer and starts what the pool keeps in the background.
func openPool(connector driver.Connector, cfg Config, holds *connectionHolds, logger logging.Logger) (*sql.DB, func()) {
	if cfg.Warm == nil {
		db := sql.OpenDB(validatingConnector{Connector: connector, holds: holds})
		configurePool(db, cfg)
		return db, func() {}
	}
	warm := newWarmConnector(connector, cfg, logger)
	db := sql.OpenDB(validatingConnector{Connector: warm, holds: holds})
	startup := cfg
	startup.MaxOpenConns, startup.MaxIdleConns = 1, 1
	configurePool(db, startup)
	return db, func() {
		// The connection that answered the startup checks is cold.
		db.SetMaxIdleConns(-1)
		cfg.MaxOpenConns--
		cfg.MaxIdleConns = min(cfg.MaxIdleConns, cfg.MaxOpenConns)
		warm.start()
		configurePool(db, cfg)
	}
}

func configurePool(db *sql.DB, cfg Config) {
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
}

// retireAtKey holds, in a connection's pgconn custom data, the time after which
// the pool must not hand that connection out again.
const retireAtKey = "frameworks.retire_at"

// connectionLifetimeJitter returns a fraction in [0, 1) that places one
// connection's retirement within the last quarter of ConnMaxLifetime.
var connectionLifetimeJitter = rand.Float64

// connectionLifetime is how long one connection may serve before it retires.
// Connections a burst opened together would otherwise all retire together, and
// every request that follows would pay a cold catalog at the same moment.
func connectionLifetime(maxLifetime time.Duration) time.Duration {
	if maxLifetime <= 0 {
		return 0
	}
	return maxLifetime - time.Duration(connectionLifetimeJitter()*float64(maxLifetime)/4)
}

// lifetimeOptions retires each connection at its own jittered lifetime. The
// driver calls the reset hook when the pool hands out a connection it used
// before, and database/sql replaces a connection whose reset returns
// driver.ErrBadConn without failing the caller. SetConnMaxLifetime still bounds
// connections that sit idle past their retirement.
func lifetimeOptions(maxLifetime time.Duration) []stdlib.OptionOpenDB {
	if maxLifetime <= 0 {
		return nil
	}
	return []stdlib.OptionOpenDB{
		stdlib.OptionAfterConnect(func(_ context.Context, conn *pgx.Conn) error {
			conn.PgConn().CustomData()[retireAtKey] = time.Now().Add(connectionLifetime(maxLifetime))
			return nil
		}),
		stdlib.OptionResetSession(func(_ context.Context, conn *pgx.Conn) error {
			if retireAt, ok := conn.PgConn().CustomData()[retireAtKey].(time.Time); ok && !time.Now().Before(retireAt) {
				return driver.ErrBadConn
			}
			return nil
		}),
	}
}

// validatingConnector hands database/sql connections that report whether pgx closed them. pgx closes a connection
// when a query's context ends mid-flight or the transport fails, and returns it to the pool as if it were healthy;
// database/sql then hands it to the next caller, whose session reset finds it closed and costs that caller one of its
// three attempts. In a burst where many requests run out of time, a waiting caller could receive three closed
// connections in a row and fail with driver.ErrBadConn while its own deadline was far off. driver.Validator lets the
// pool discard a closed connection when it is returned, before anyone else receives it.
//
// The same hooks time each hold for ConnectionHolds: database/sql opens a connection, or resets a reused one, on the
// goroutine that takes it, and validates or closes it when that goroutine is done.
type validatingConnector struct {
	driver.Connector
	holds *connectionHolds
}

func (c validatingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if pgxConn, ok := conn.(*stdlib.Conn); ok {
		validating := &validatingConn{Conn: pgxConn, hold: connectionHold{holds: c.holds}}
		validating.hold.begin()
		return validating, nil
	}
	return conn, nil
}

// Close passes the pool's close on to the connector it wraps.
func (c validatingConnector) Close() error { return closeConnector(c.Connector) }

// validatingConn is a pgx database/sql connection; embedding keeps every optional driver interface it implements.
type validatingConn struct {
	*stdlib.Conn
	hold connectionHold
}

// ResetSession implements driver.SessionResetter; database/sql calls it when it hands out a connection it used before.
func (c *validatingConn) ResetSession(ctx context.Context) error {
	if err := c.Conn.ResetSession(ctx); err != nil {
		return err
	}
	c.hold.begin()
	return nil
}

// IsValid implements driver.Validator; database/sql calls it when a connection comes back.
func (c *validatingConn) IsValid() bool {
	c.hold.end()
	return !c.Conn.Conn().IsClosed()
}

// Close ends the hold of a connection the pool discards instead of validating.
func (c *validatingConn) Close() error {
	c.hold.end()
	return c.Conn.Close()
}

// withPgxExecMode adds default_query_exec_mode=exec to a DSN unless already set.
// pgx's ParseConfig consumes this param (it is stripped from RuntimeParams, not
// sent to the server). Applied at connect time rather than baked into the
// provisioned DATABASE_URL so the pgx-only param stays out of psql diagnostics.
//
// Handles both DSN shapes pgx/lib/pq accept: URL form (postgres://...) and
// keyword/value form (host=... dbname=...). Operator-supplied DATABASE_URL
// bypasses provisioning and may use either, so we must not corrupt the latter.
func withPgxExecMode(rawDSN string) (string, error) {
	const param = "default_query_exec_mode"
	trimmed := strings.TrimSpace(rawDSN)
	isURL := strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://")
	if !isURL {
		// Keyword/value DSN (or empty/unknown): append the keyword form unless
		// it is already present. Do not url.Parse it (that would corrupt it).
		if trimmed == "" || strings.Contains(rawDSN, param+"=") {
			return rawDSN, nil
		}
		return rawDSN + " " + param + "=exec", nil
	}
	u, err := url.Parse(rawDSN)
	if err != nil {
		return "", fmt.Errorf("failed to parse database URL: %w", err)
	}
	q := u.Query()
	if q.Get(param) == "" {
		q.Set(param, "exec")
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// connConfig is the driver configuration every physical connection Connect
// opens uses.
func connConfig(rawURL string) (*pgx.ConnConfig, error) {
	dsn, err := withPgxExecMode(rawURL)
	if err != nil {
		return nil, err
	}
	pgxConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to parse database configuration: %w", err)
	}
	// Ledger timestamps without a timezone represent UTC instants. Set this in
	// the startup parameters so every physical connection, including failover
	// connections, casts timestamps consistently regardless of server defaults.
	for key := range pgxConfig.RuntimeParams {
		if strings.EqualFold(key, "timezone") {
			delete(pgxConfig.RuntimeParams, key)
		}
	}
	pgxConfig.RuntimeParams["timezone"] = "UTC"
	for key, value := range serverSocketParams {
		pgxConfig.RuntimeParams[key] = value
	}
	pgxConfig.DialFunc = postgresDialer(pgxConfig.ConnectTimeout).DialContext
	return pgxConfig, nil
}

// postgresDialer opens every database connection, bounding each connect
// attempt by the DSN's connect_timeout. An idle session is probed by
// clientKeepAlive and a statement the server never acknowledges fails after
// clientUserTimeout (controlClientSocket).
func postgresDialer(connectTimeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: connectTimeout, KeepAliveConfig: clientKeepAlive, Control: controlClientSocket}
}

// serverSocketParams are startup parameters that set the server backend's own
// socket. A session advisory lock lasts until the server ends the session that
// holds it, and a client host that vanishes without closing its connection (a
// null route, a power loss) sends no FIN: with operating system defaults the
// server keeps that backend, and its locks, for about two hours of keepalive on
// an idle socket, or about fifteen minutes of retransmissions after it sent
// something. With these the server probes an idle socket after 10 s, every 5 s,
// and gives up after 4 unanswered probes, and tcp_user_timeout drops a socket
// whose sent data stays unacknowledged for 30 s, so a vanished client's session
// and every lock it held end within about 30 s. Every pool session gets them
// because any of them can come to hold a session lock, and a vanished client's
// open transactions end with its session too. PostgreSQL 12 and later and the
// PostgreSQL 15 based YSQL of YugabyteDB 2025.2 and 2026.1 accept all four as USERSET
// parameters; on a Unix socket the server ignores them.
var serverSocketParams = map[string]string{
	"tcp_keepalives_idle":     "10s",
	"tcp_keepalives_interval": "5s",
	"tcp_keepalives_count":    "4",
	"tcp_user_timeout":        "30s",
}

// clientKeepAlive is the same probing on this side, so a replica cut off from
// the database finds an idle session dead within about 30 s: the next
// statement on it fails at once, which is how a SessionLeader proving its hold
// learns it lost the lock, instead of after Go's default of two and a half
// minutes.
var clientKeepAlive = net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 4}

// Connect establishes a database connection with the given configuration
func Connect(cfg Config, logger logging.Logger) (PostgresConn, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("database URL is required")
	}

	// Use pgx's unnamed-statement exec mode (no server-side prepared-statement
	// cache). The smart driver's default (cache_statement) returns "cached plan
	// must not change result type" TO THE CALLER on the first query after online
	// (expand/contract) DDL changes a table's result columns; it invalidates the
	// cache for the next call but does NOT transparently retry the failing one,
	// and most query paths are not wrapped in RetryPostgres. Exec mode avoids that
	// class entirely (and is closest to lib/pq's per-query behavior). Set here,
	// not in the provisioned DATABASE_URL, so it never leaks into psql diagnostics.
	// See docs/architecture/database-ha.md.
	pgxConfig, err := connConfig(cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.ServiceName != "" {
		pgxConfig.Tracer = postgresContractTracer{service: cfg.ServiceName}
	}
	holds := newConnectionHolds(cfg.ServiceName, cfg.Pool)
	// The pool settings apply before probing, so the probe borrows a connection
	// under the same limits the service will use.
	db, ready := openPool(stdlib.GetConnector(*pgxConfig, lifetimeOptions(cfg.ConnMaxLifetime)...), cfg, holds, logger)

	pingTimeout := cfg.PingTimeout
	if pingTimeout <= 0 {
		pingTimeout = defaultPingTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}
	if cfg.ServiceName != "" {
		if err := VerifyPostgresCapabilities(ctx, cfg.ServiceName, func(ctx context.Context, probe string) error {
			rows, queryErr := db.QueryContext(ctx, probe)
			if queryErr != nil {
				return queryErr
			}
			defer func() { _ = rows.Close() }()
			// The engine can raise an executing probe's error after the first row, so read every row before
			// asking for the result.
			for rows.Next() {
			}
			return rows.Err()
		}); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	poolHolds.Store(db, holds)
	ready()

	logger.WithFields(logging.Fields{
		"max_open_conns":     cfg.MaxOpenConns,
		"max_idle_conns":     cfg.MaxIdleConns,
		"conn_max_lifetime":  cfg.ConnMaxLifetime,
		"conn_max_idle_time": cfg.ConnMaxIdleTime,
	}).Info("Database connected")

	return db, nil
}

// MustConnect is like Connect but exits after bounded startup retries.
func MustConnect(cfg Config, logger logging.Logger) PostgresConn {
	deadline := time.Now().Add(mustConnectTimeout)
	delay := mustConnectInitialDelay
	attempt := 1

	for {
		db, err := Connect(cfg, logger)
		if err == nil {
			return db
		}

		if time.Now().Add(delay).After(deadline) {
			logger.WithError(err).WithField("attempt", attempt).Fatal("Failed to connect to database")
		}

		logger.WithError(err).WithFields(logging.Fields{
			"attempt":  attempt,
			"retry_in": delay.String(),
		}).Warn("Database connection failed; retrying")

		time.Sleep(delay)
		if delay < mustConnectMaxDelay {
			delay *= 2
			if delay > mustConnectMaxDelay {
				delay = mustConnectMaxDelay
			}
		}
		attempt++
	}
}
