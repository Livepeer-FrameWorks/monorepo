package methodaccess

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// errRecorded ends a handler at its first statement: what that statement was
// bound to is all the check needs.
var errRecorded = errors.New("statement recorded")

// Recorder is a database that records the arguments of every statement and
// fails it. A handler under test hands it to its queries in place of the real
// database.
type Recorder struct {
	// Shared names sqlc queries that read platform settings and no customer's
	// data. They return no rows and are not recorded.
	Shared []string

	mu         sync.Mutex
	statements []statement
}

type statement struct {
	query string
	args  []string
}

// DB opens a database handle on the recorder.
func (r *Recorder) DB() *sql.DB { return sql.OpenDB(connector{r}) }

func (r *Recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = nil
}

func (r *Recorder) recorded() []statement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]statement(nil), r.statements...)
}

// String names the statement by its first line, which is the sqlc query name of
// a generated query.
func (s statement) String() string {
	first, _, _ := strings.Cut(strings.TrimSpace(s.query), "\n")
	return fmt.Sprintf("%s, args %q", first, s.args)
}

func (s statement) carries(tenantID string) bool {
	for _, arg := range s.args {
		if strings.Contains(arg, tenantID) {
			return true
		}
	}
	return false
}

func (r *Recorder) shared(query string) bool {
	for _, name := range r.Shared {
		if strings.Contains(query, "-- name: "+name+" ") {
			return true
		}
	}
	return false
}

func (r *Recorder) record(query string, args []driver.NamedValue) error {
	rendered := make([]string, 0, len(args))
	for _, arg := range args {
		if raw, ok := arg.Value.([]byte); ok {
			rendered = append(rendered, string(raw))
			continue
		}
		rendered = append(rendered, fmt.Sprint(arg.Value))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, statement{query: query, args: rendered})
	return errRecorded
}

type connector struct{ recorder *Recorder }

func (c connector) Connect(context.Context) (driver.Conn, error) { return conn(c), nil }
func (c connector) Driver() driver.Driver                        { return recorderDriver{} }

type recorderDriver struct{}

func (recorderDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("open the recorder with Recorder.DB")
}

type conn struct{ recorder *Recorder }

func (c conn) Prepare(query string) (driver.Stmt, error) { return stmt{c, query}, nil }
func (conn) Close() error                                { return nil }
func (conn) Begin() (driver.Tx, error)                   { return tx{}, nil }
func (conn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return tx{}, nil
}
func (c conn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.recorder.shared(query) {
		return noRows{}, nil
	}
	return nil, c.recorder.record(query, args)
}
func (c conn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return nil, c.recorder.record(query, args)
}

// CheckNamedValue accepts every argument type, as the ClickHouse driver does
// for slices and times.
func (conn) CheckNamedValue(value *driver.NamedValue) error {
	if valuer, ok := value.Value.(driver.Valuer); ok {
		resolved, err := valuer.Value()
		if err != nil {
			return err
		}
		value.Value = resolved
	}
	return nil
}

type stmt struct {
	conn  conn
	query string
}

func (stmt) Close() error  { return nil }
func (stmt) NumInput() int { return -1 }
func (s stmt) Exec(args []driver.Value) (driver.Result, error) {
	return nil, s.conn.recorder.record(s.query, namedValues(args))
}
func (s stmt) Query(args []driver.Value) (driver.Rows, error) {
	return nil, s.conn.recorder.record(s.query, namedValues(args))
}

func namedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	return named
}

type tx struct{}

func (tx) Commit() error   { return nil }
func (tx) Rollback() error { return nil }

type noRows struct{}

func (noRows) Columns() []string         { return nil }
func (noRows) Close() error              { return nil }
func (noRows) Next([]driver.Value) error { return io.EOF }

// Statements is the number of recorded statements.
func (r *Recorder) Statements() int { return len(r.recorded()) }
