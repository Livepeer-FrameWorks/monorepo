package metabase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const clickHouseEngine = "clickhouse"

// ErrConnectionHidden is returned when Metabase answers a database without its
// connection details, which it does for an API key outside the Administrators
// group.
var ErrConnectionHidden = errors.New("metabase returned no connection details: the API key is not in Metabase's Administrators group (Admin settings → Authentication → API keys → edit the key → group Administrators)")

// ClickHouseConnection is the connection the managed Metabase ClickHouse
// database must hold: the fields of the clickhouse driver's details that the
// cluster manifest and its env_files decide.
type ClickHouseConnection struct {
	Host     string
	Port     int
	User     string
	DBName   string
	Password string
}

// Access is how to reach and authenticate to the Metabase API.
type Access struct {
	BaseURL    string
	SessionID  string
	APIKey     string
	HTTPClient *http.Client
}

// ConnectionDrift is one connection field whose stored value differs from the
// one the manifest decides.
type ConnectionDrift struct {
	Field   string
	Current string
	Desired string
}

func (d ConnectionDrift) String() string {
	current := d.Current
	if current == "" {
		current = "(unset)"
	}
	return fmt.Sprintf("%s %s -> %s", d.Field, current, d.Desired)
}

// DatabaseState is what Metabase holds for the managed ClickHouse database.
// Password drift is never reported: Metabase returns the stored password
// redacted.
type DatabaseState struct {
	ID    int
	Found bool
	Drift []ConnectionDrift

	details map[string]any
}

// DriftSummary joins the drifted fields for one line of output.
func (s DatabaseState) DriftSummary() string {
	parts := make([]string, 0, len(s.Drift))
	for _, d := range s.Drift {
		parts = append(parts, d.String())
	}
	return strings.Join(parts, ", ")
}

type metabaseDatabase struct {
	ID      int            `json:"id"`
	Name    string         `json:"name"`
	Engine  string         `json:"engine"`
	Details map[string]any `json:"details"`
}

func newClient(access Access) (client, error) {
	if strings.TrimSpace(access.BaseURL) == "" {
		return client{}, errors.New("metabase URL is required")
	}
	if strings.TrimSpace(access.SessionID) == "" && strings.TrimSpace(access.APIKey) == "" {
		return client{}, errors.New("metabase session id or API key is required")
	}
	httpClient := access.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return client{
		baseURL:   strings.TrimRight(access.BaseURL, "/"),
		sessionID: access.SessionID,
		apiKey:    access.APIKey,
		http:      httpClient,
	}, nil
}

// InspectClickHouseDatabase reads the Metabase database named name (or with
// id, when non-zero) and reports how its connection differs from want.
func InspectClickHouseDatabase(ctx context.Context, access Access, name string, id int, want ClickHouseConnection) (DatabaseState, error) {
	c, err := newClient(access)
	if err != nil {
		return DatabaseState{}, err
	}
	return c.inspectClickHouseDatabase(ctx, name, id, want)
}

// EnsureClickHouseDatabase converges the Metabase database named name (or
// with id, when non-zero) onto want and returns its id: it creates a missing
// database, and rewrites a drifted connection with every other stored detail
// kept as it is. A dry run reports the change and writes nothing; it returns
// 0 for a database it would create.
func EnsureClickHouseDatabase(ctx context.Context, access Access, name string, id int, want ClickHouseConnection, dryRun bool, out io.Writer) (int, error) {
	c, err := newClient(access)
	if err != nil {
		return 0, err
	}
	if out == nil {
		out = io.Discard
	}
	return c.ensureClickHouseDatabase(ctx, name, id, want, dryRun, out)
}

func (c client) inspectClickHouseDatabase(ctx context.Context, name string, id int, want ClickHouseConnection) (DatabaseState, error) {
	if id == 0 {
		resolved, err := c.resolveEntityID(ctx, "/api/database", 0, name)
		if errors.Is(err, errNotFound) {
			return DatabaseState{}, nil
		}
		if err != nil {
			return DatabaseState{}, fmt.Errorf("list Metabase databases: %w", err)
		}
		id = resolved
	}
	var db metabaseDatabase
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/database/%d", id), nil, &db); err != nil {
		return DatabaseState{}, fmt.Errorf("read Metabase database %d: %w", id, err)
	}
	if db.Engine != clickHouseEngine {
		return DatabaseState{}, fmt.Errorf("metabase database %q (id %d) uses engine %q, not %s", db.Name, id, db.Engine, clickHouseEngine)
	}
	if db.Details == nil {
		return DatabaseState{}, fmt.Errorf("database %q (id %d): %w", db.Name, id, ErrConnectionHidden)
	}
	state := DatabaseState{ID: id, Found: true, details: db.Details}
	compare := func(field, desired string, equal func(a, b string) bool) {
		current := detailString(db.Details[field])
		if !equal(current, desired) {
			state.Drift = append(state.Drift, ConnectionDrift{Field: field, Current: current, Desired: desired})
		}
	}
	exact := func(a, b string) bool { return a == b }
	compare("host", want.Host, strings.EqualFold)
	compare("port", strconv.Itoa(want.Port), exact)
	compare("user", want.User, exact)
	compare("dbname", want.DBName, exact)
	return state, nil
}

func (c client) ensureClickHouseDatabase(ctx context.Context, name string, id int, want ClickHouseConnection, dryRun bool, out io.Writer) (int, error) {
	state, err := c.inspectClickHouseDatabase(ctx, name, id, want)
	if err != nil {
		return 0, err
	}
	target := fmt.Sprintf("%s:%d as %s, database %s", want.Host, want.Port, want.User, want.DBName)
	if !state.Found {
		if dryRun {
			fmt.Fprintf(out, "create database %q (clickhouse %s)\n", name, target)
			return 0, nil
		}
		details := map[string]any{"ssl": false}
		applyClickHouseConnection(details, want)
		var created struct {
			ID int `json:"id"`
		}
		if err := c.do(ctx, http.MethodPost, "/api/database", map[string]any{"name": name, "engine": clickHouseEngine, "details": details}, &created); err != nil {
			return 0, fmt.Errorf("create Metabase database %q: %w", name, err)
		}
		fmt.Fprintf(out, "created database %q (clickhouse %s)\n", name, target)
		return created.ID, nil
	}
	if len(state.Drift) == 0 {
		return state.ID, nil
	}
	if dryRun {
		fmt.Fprintf(out, "update database %q connection: %s\n", name, state.DriftSummary())
		return state.ID, nil
	}
	// Metabase replaces details wholesale on PUT, so the stored map is sent
	// back with only the manifest's fields replaced; settings an operator
	// chose (ssl, tunnels, additional options) stay as they are.
	details := maps.Clone(state.details)
	applyClickHouseConnection(details, want)
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/database/%d", state.ID), map[string]any{"details": details}, nil); err != nil {
		return 0, fmt.Errorf("update Metabase database %q connection (%s): %w", name, state.DriftSummary(), err)
	}
	fmt.Fprintf(out, "updated database %q connection: %s\n", name, state.DriftSummary())
	return state.ID, nil
}

func applyClickHouseConnection(details map[string]any, want ClickHouseConnection) {
	details["host"] = want.Host
	details["port"] = want.Port
	details["user"] = want.User
	details["dbname"] = want.DBName
	details["password"] = want.Password
}

// detailString renders a stored detail value for comparison; JSON numbers
// decode as float64 and a port may also be stored as a string.
func detailString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}
