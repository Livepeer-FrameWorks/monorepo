// Package datamigrate is the shared library for service-owned background data
// migrations. Each adopting service registers its migrations at startup,
// stores per-job and per-scope state in two tables that this package owns,
// and exposes the standard CLI surface through this package's handlers.
//
// Empty-state contract: an empty Registry() is valid; callers that consume
// catalog-required migrations must surface a NotRegisteredError distinctly
// from "registered but pending" — never report safety when the foundation
// has not been adopted by the relevant service.
package datamigrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"sync"
)

// DB is the database surface passed to migration code. *sql.DB and *sql.Tx
// both satisfy it; dry-runs receive a read-only transaction.
type DB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Migration is one declared service-owned data migration. Run is the worker
// loop; Verify is an optional read-only assertion that the result is correct.
type Migration struct {
	ID string
	// StateNamespace separates one service's logical datasets in shared state.
	// The CLI/catalog ID stays stable; empty preserves existing storage keys.
	StateNamespace      string
	Service             string
	IntroducedIn        string
	RequiredBeforePhase string // postdeploy | contract
	Description         string
	DependsOn           []string
	// Irreversible marks a migration whose writes a service rollback cannot
	// undo; restoring the previous release requires restoring its data.
	Irreversible bool

	Run    func(ctx context.Context, db DB, opts RunOptions) (Progress, error)
	Verify func(ctx context.Context, db DB) error
	Scopes func(ctx context.Context, db DB) ([]ScopeKey, error)
	// Report is an optional read-only listing the verify subcommand prints
	// ahead of Verify's verdict, so the operator sees the rows behind a failed
	// or acknowledged invariant. It never gates completion.
	Report func(ctx context.Context, db DB) ([]string, error)
}

// ScopeKey partitions a migration's work. Whole-job migrations use the zero
// value; per-tenant migrations set Kind="tenant" and Value=<uuid>.
type ScopeKey struct {
	Kind  string
	Value string
}

// IsZero reports whether this is the whole-job scope (no partition).
func (s ScopeKey) IsZero() bool { return s.Kind == "" && s.Value == "" }

// RunOptions controls one Run invocation. The library calls Run repeatedly
// with the same options until Progress.Done is true; the worker is
// responsible for honoring BatchSize and resuming from its checkpoint.
type RunOptions struct {
	BatchSize  int
	DryRun     bool
	Scope      ScopeKey
	Checkpoint json.RawMessage
}

// Progress is what the worker reports back to the library at each batch
// boundary. The library persists Checkpoint so a later Run can resume.
type Progress struct {
	Scanned    int64
	Changed    int64
	Skipped    int64
	Errors     int64
	Checkpoint json.RawMessage
	Done       bool
	// Summary states what the call covered (for example rows scanned per
	// column). Findings names individual rows it could not process, capped by
	// the migration; FindingsTotal counts all of them. The dry-run subcommand
	// prints all three. None may carry secret or row payload values.
	Summary       []string
	Findings      []string
	FindingsTotal int64
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Migration{}
)

const AdoptionMarkerDir = "/etc/frameworks/data-migrations"

// AdoptionMarkerPath is the remote marker the cluster CLI checks before it
// invokes a service's data-migrations subcommand.
func AdoptionMarkerPath(service string) string {
	name := strings.TrimSpace(service)
	if name == "" {
		name = "unknown"
	}
	return path.Join(AdoptionMarkerDir, name+".enabled")
}

// Register adds a migration to the process-wide registry. Services call this
// from init() or service bootstrap. Re-registration of the same id panics —
// IDs must be unique across the binary.
func Register(m Migration) {
	if m.ID == "" {
		panic("datamigrate.Register: empty ID")
	}
	if m.Service == "" {
		panic("datamigrate.Register: empty Service for " + m.ID)
	}
	if m.Run == nil {
		panic("datamigrate.Register: nil Run for " + m.ID)
	}
	for _, dependency := range m.DependsOn {
		if strings.TrimSpace(dependency) == "" || dependency == m.ID {
			panic("datamigrate.Register: invalid dependency for " + m.ID)
		}
	}
	if strings.TrimSpace(m.StateNamespace) != m.StateNamespace || strings.ContainsAny(m.StateNamespace, "@\x00") {
		panic("datamigrate.Register: invalid state namespace")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[m.ID]; exists {
		panic("datamigrate.Register: duplicate ID " + m.ID)
	}
	for _, existing := range registry {
		if storageMigrationID(existing.ID, existing.StateNamespace) == storageMigrationID(m.ID, m.StateNamespace) {
			panic("datamigrate.Register: duplicate state identity " + m.ID)
		}
	}
	registry[m.ID] = m
}

// Registry returns every registered migration, sorted by (Service, IntroducedIn, ID).
func Registry() []Migration {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return orderedRegistryLocked()
}

func orderedRegistryLocked() []Migration {
	base := make([]Migration, 0, len(registry))
	for _, m := range registry {
		base = append(base, m)
	}
	sort.Slice(base, func(i, j int) bool {
		if base[i].Service != base[j].Service {
			return base[i].Service < base[j].Service
		}
		if base[i].IntroducedIn != base[j].IntroducedIn {
			return base[i].IntroducedIn < base[j].IntroducedIn
		}
		return base[i].ID < base[j].ID
	})
	byID := make(map[string]Migration, len(base))
	for _, migration := range base {
		byID[migration.ID] = migration
	}
	state := make(map[string]uint8, len(base))
	out := make([]Migration, 0, len(base))
	var visit func(Migration)
	visit = func(migration Migration) {
		switch state[migration.ID] {
		case 1:
			panic("datamigrate.Registry: dependency cycle at " + migration.ID)
		case 2:
			return
		}
		state[migration.ID] = 1
		for _, dependencyID := range migration.DependsOn {
			if dependency, ok := byID[dependencyID]; ok {
				visit(dependency)
			}
		}
		state[migration.ID] = 2
		out = append(out, migration)
	}
	for _, migration := range base {
		visit(migration)
	}
	return out
}

// Lookup returns the registered migration with id, or nil.
func Lookup(id string) *Migration {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if m, ok := registry[id]; ok {
		return &m
	}
	return nil
}

// ByService returns every registered migration owned by service.
func ByService(service string) []Migration {
	registryMu.RLock()
	defer registryMu.RUnlock()
	var out []Migration
	for _, m := range orderedRegistryLocked() {
		if m.Service == service {
			out = append(out, m)
		}
	}
	return out
}

// ReplaceRegistryForTest empties the process-wide registry and returns a
// function that restores its previous contents. Service tests use it to hold
// exactly the migrations their binary registers, independent of what other
// tests in the same process registered.
func ReplaceRegistryForTest() (restore func()) {
	registryMu.Lock()
	previous := registry
	registry = map[string]Migration{}
	registryMu.Unlock()
	return func() {
		registryMu.Lock()
		registry = previous
		registryMu.Unlock()
	}
}

// resetForTest clears the registry. Tests only.
func resetForTest() {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry = map[string]Migration{}
}

func migrationStateID(id string) string {
	if migration := Lookup(id); migration != nil && migration.StateNamespace != "" {
		return storageMigrationID(id, migration.StateNamespace)
	}
	return id
}

func storageMigrationID(id, namespace string) string {
	if namespace == "" {
		return id
	}
	return id + "@" + namespace
}
