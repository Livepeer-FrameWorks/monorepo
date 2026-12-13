// Package electedjob makes a job that one elected replica runs observable from
// every replica of its service.
//
// The holder of an elected job's lease records, in a store every replica
// reads, who it is, when it last proved it holds the lease and when it last
// finished a unit of work. Every replica exports those records together with
// its own identity. A job then stays observable when its leader cannot be
// scraped: a leader cut off from monitoring but not from the store keeps
// recording, and an alert can tell "leader X is unobservable but the job
// progresses" from "the job makes no progress".
//
// Leadership itself is not decided here. A leader keeps its lease for as long
// as the lease's own store lets it (a Postgres session lock, a Redis key with
// a TTL), not for as long as monitoring or its peers can reach it.
package electedjob

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// State is one elected job as its store records it.
type State struct {
	Job       string
	Holder    string
	Heartbeat time.Time
	// Progress is zero until a holder finished a unit of work.
	Progress time.Time
}

// Source reads every elected job its store records.
type Source interface {
	Snapshot(ctx context.Context) ([]State, error)
}

// Recorder is what a lease holder reports to the store.
type Recorder interface {
	// Held records that holder holds job's lease now.
	Held(ctx context.Context, job, holder string) error
	// Progressed records that holder holds job's lease and finished a unit of
	// the job's work now.
	Progressed(ctx context.Context, job, holder string) error
}

// ReplicaID is the identity a replica records as a lease holder and exports
// as its own. It is the host name, which names the replica's host or
// container, and falls back to the process ID when the host has no name.
func ReplicaID() string {
	if name, err := os.Hostname(); err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return fmt.Sprintf("pid-%d", os.Getpid())
}

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// PostgresStore records elected jobs in <schema>.elected_jobs of the
// service's own database, the database whose session locks elect the jobs.
// Timestamps come from the database clock, so replicas with skewed clocks
// record comparable times.
type PostgresStore struct {
	db    *sql.DB
	table string
}

// NewPostgresStore returns the store in schema's elected_jobs table.
func NewPostgresStore(db *sql.DB, schema string) (*PostgresStore, error) {
	if db == nil {
		return nil, errors.New("elected job store: nil database")
	}
	if !schemaName.MatchString(schema) {
		return nil, fmt.Errorf("elected job store: invalid schema %q", schema)
	}
	return &PostgresStore{db: db, table: schema + ".elected_jobs"}, nil
}

// Held records holder as job's lease holder with a fresh heartbeat.
func (s *PostgresStore) Held(ctx context.Context, job, holder string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO `+s.table+` (job_name, holder, heartbeat_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (job_name) DO UPDATE
		SET holder = EXCLUDED.holder, heartbeat_at = EXCLUDED.heartbeat_at`,
		job, holder)
	if err != nil {
		return fmt.Errorf("record elected job %s holder: %w", job, err)
	}
	return nil
}

// Progressed records holder as job's lease holder with a fresh heartbeat and
// progress time.
func (s *PostgresStore) Progressed(ctx context.Context, job, holder string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO `+s.table+` (job_name, holder, heartbeat_at, progress_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (job_name) DO UPDATE
		SET holder = EXCLUDED.holder, heartbeat_at = EXCLUDED.heartbeat_at, progress_at = EXCLUDED.progress_at`,
		job, holder)
	if err != nil {
		return fmt.Errorf("record elected job %s progress: %w", job, err)
	}
	return nil
}

// Snapshot reads every recorded job. The table holds one row per job name of
// the service, so it is read whole.
func (s *PostgresStore) Snapshot(ctx context.Context) ([]State, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_name, holder, heartbeat_at, progress_at FROM `+s.table)
	if err != nil {
		return nil, fmt.Errorf("read elected jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []State
	for rows.Next() {
		var (
			st       State
			progress sql.NullTime
		)
		if err := rows.Scan(&st.Job, &st.Holder, &st.Heartbeat, &progress); err != nil {
			return nil, fmt.Errorf("scan elected job: %w", err)
		}
		if progress.Valid {
			st.Progress = progress.Time
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read elected jobs: %w", err)
	}
	return out, nil
}

// Reporter records one replica's leases of its service's elected jobs. A
// failed write is logged and never stops the job: the record is for
// observation only.
type Reporter struct {
	recorder Recorder
	holder   string
	logger   logging.Logger

	mu      sync.Mutex
	failing map[string]bool
}

// reportTimeout bounds one record write so a stalled store cannot hold the
// job that reports.
const reportTimeout = 5 * time.Second

// NewReporter returns a reporter that records holder's leases. A nil
// recorder reports nothing.
func NewReporter(recorder Recorder, holder string, logger logging.Logger) *Reporter {
	return &Reporter{recorder: recorder, holder: holder, logger: logger, failing: map[string]bool{}}
}

// Held records that this replica holds job's lease.
func (r *Reporter) Held(ctx context.Context, job string) {
	if r == nil || r.recorder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	r.logResult(job, r.recorder.Held(ctx, job, r.holder))
}

// Progressed records that this replica holds job's lease and finished a unit
// of its work.
func (r *Reporter) Progressed(ctx context.Context, job string) {
	if r == nil || r.recorder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	r.logResult(job, r.recorder.Progressed(ctx, job, r.holder))
}

// logResult warns on the first failure of a run of failed writes for job and
// logs the rest at debug level.
func (r *Reporter) logResult(job string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wasFailing := r.failing[job]
	r.failing[job] = err != nil
	if r.logger == nil {
		return
	}
	switch {
	case err != nil && !wasFailing:
		r.logger.WithError(err).WithField("elected_job", job).Warn("Elected job record write failed; the job keeps running")
	case err != nil:
		r.logger.WithError(err).WithField("elected_job", job).Debug("Elected job record write still failing")
	case wasFailing:
		r.logger.WithField("elected_job", job).Info("Elected job record write recovered")
	}
}
