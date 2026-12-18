//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// claimLoadRowsPerReadRequest bounds the storage read requests a claim or
// observation statement may add as its queue grows: one per this many added
// rows. A set read fetches about a thousand rows per request, and the queue
// grows by more rows than any of these statements reads, so a sound plan
// stays several times under the bound; one round trip per queued row adds one
// request per few dozen rows, several times over it.
const claimLoadRowsPerReadRequest = 500

func TestMediaAuthorityDeadlineClaimLoad_RealPG(t *testing.T) {
	testMediaAuthorityDeadlineClaimLoad(t, startCommodoreRealPG(t), false)
}

func TestMediaAuthorityDeadlineClaimLoad_RealYugabyte(t *testing.T) {
	testMediaAuthorityDeadlineClaimLoad(t, startPlacementDeliveryYugabyte(t, "deadline_claim_load"), true)
}

// claimLoadShape is one seeded generation of the delivery queue. Version 2 is
// current for every authority. Its deliveries are the acknowledged history, the
// pending short-lease backlog, and a few rejections; version 1 is superseded
// history, apart from obsolete rows still pending that the claim must pass over.
type claimLoadShape struct {
	authorities, acknowledged, pending, rejected, obsolete int
}

// rows counts the version, current and delivery rows the shape adds.
func (s claimLoadShape) rows() int {
	return 2*s.authorities + s.authorities + s.authorities + s.acknowledged + s.pending + s.rejected
}

func seedClaimLoad(ctx context.Context, t *testing.T, db *sql.DB, prefix string, cells int, shape claimLoadShape) {
	t.Helper()
	for _, seed := range []struct {
		statement string
		args      []any
	}{
		{`INSERT INTO commodore.media_authority_versions
    (authority_kind,authority_id,authority_version,payload_schema_version,payload,payload_sha256,source_revisions,issued_at,refresh_after,valid_until)
SELECT 'tenant',$2::text||n,v,2,''::bytea,decode(repeat('00',32),'hex'),'[]'::jsonb,NOW(),NOW()+INTERVAL '10 minutes',NOW()+INTERVAL '20 minutes'
FROM generate_series(1,$1::integer) AS n, generate_series(1,2) AS v`, []any{shape.authorities, prefix}},
		{`INSERT INTO commodore.media_authority_current (authority_kind,authority_id,authority_version)
SELECT 'tenant',$2::text||n,2 FROM generate_series(1,$1::integer) AS n`, []any{shape.authorities, prefix}},
		{`INSERT INTO commodore.media_authority_deliveries
    (authority_kind,authority_id,authority_version,cell_id,signed_envelope,short_lease,status,next_attempt_at,created_at)
SELECT 'tenant',$4::text||n,1,'cell-'||(n%$3::integer),'\x00'::bytea,TRUE,
       CASE WHEN n<=$2 THEN 'pending' ELSE 'superseded' END,
       NOW()-INTERVAL '1 second',NOW()-INTERVAL '2 hours'+n*INTERVAL '1 millisecond'
FROM generate_series(1,$1::integer) AS n`, []any{shape.authorities, shape.obsolete, cells, prefix}},
		{`INSERT INTO commodore.media_authority_deliveries
    (authority_kind,authority_id,authority_version,cell_id,signed_envelope,short_lease,status,next_attempt_at,created_at)
SELECT 'tenant',$5::text||n,2,'cell-'||(n%$4::integer),'\x00'::bytea,TRUE,
       CASE WHEN n<=$1::integer THEN 'acknowledged' WHEN n<=$1::integer+$2::integer THEN 'pending' ELSE 'rejected' END,
       NOW()-INTERVAL '1 second',NOW()-INTERVAL '1 hour'+n*INTERVAL '1 millisecond'
FROM generate_series(1,$1::integer+$2::integer+$3::integer) AS n`, []any{shape.acknowledged, shape.pending, shape.rejected, cells, prefix}},
	} {
		if _, err := db.ExecContext(ctx, seed.statement, seed.args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"media_authority_versions", "media_authority_current", "media_authority_deliveries"} {
		if _, err := db.ExecContext(ctx, "ANALYZE commodore."+table); err != nil {
			t.Fatal(err)
		}
	}
}

// explainingTx explains each statement it is given instead of running it.
type explainingTx struct {
	*sql.Tx
	plan []byte
}

var errClaimLoadExplained = errors.New("explained")

func (tx *explainingTx) explain(ctx context.Context, query string, args []any) error {
	if err := tx.Tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, DIST, FORMAT JSON) "+query, args...).Scan(&tx.plan); err != nil {
		return err
	}
	return errClaimLoadExplained
}

func (tx *explainingTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return nil, tx.explain(ctx, query, args)
}

func (tx *explainingTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return nil, tx.explain(ctx, query, args)
}

// claimLoadStorageReads is what one statement asked of YugabyteDB storage.
type claimLoadStorageReads struct {
	requests, rows float64
}

// explainClaimLoadStorageReads runs the call's statement twice under EXPLAIN
// (ANALYZE, DIST) in a transaction it rolls back, so a claim or sweep changes
// nothing, and returns the second run's storage reads: the first also warms
// the connection's catalog cache.
func explainClaimLoadStorageReads(ctx context.Context, t *testing.T, db *sql.DB, call func(*commodoredb.Queries) error) claimLoadStorageReads {
	t.Helper()
	sqlTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlTx.Rollback() }()
	tx := &explainingTx{Tx: sqlTx}
	for range 2 {
		if err := call(commodoredb.New(tx)); !errors.Is(err, errClaimLoadExplained) {
			t.Fatalf("explain: %v", err)
		}
	}
	var plans []struct {
		Requests *float64 `json:"Storage Read Requests"`
		Rows     *float64 `json:"Storage Rows Scanned"`
	}
	if err := json.Unmarshal(tx.plan, &plans); err != nil || len(plans) != 1 || plans[0].Requests == nil || plans[0].Rows == nil {
		t.Fatalf("read the storage reads of the plan: %v\n%s", err, tx.plan)
	}
	return claimLoadStorageReads{requests: *plans[0].Requests, rows: *plans[0].Rows}
}

// Several Commodore replicas claim one short-lease backlog at once while the
// queue observation sweeps and counts the same table, beside the superseded
// and acknowledged history a production queue keeps. Every current delivery is
// claimed exactly once, no superseded version is claimed, a cell never has two
// deliveries in flight, the sweep settles every obsolete delivery, and claims
// and observations finish inside their production budgets.
//
// On YugabyteDB the claim and the observation statements are also explained
// against a small queue and again after a queue about ten times its size, in
// backlog and in history, is added. Set reads add a storage read request per
// batch of rows; a statement that makes a storage round trip per queued row or
// per authority adds about one per row. The test bounds the added read
// requests at one per claimLoadRowsPerReadRequest added rows, which holds
// whatever the shared machine's speed.
func testMediaAuthorityDeadlineClaimLoad(t *testing.T, db *sql.DB, yugabyte bool) {
	t.Helper()
	const (
		cells    = 40
		replicas = 4
	)
	small := claimLoadShape{authorities: 2600, acknowledged: 2000, pending: 300, rejected: 5, obsolete: 30}
	large := claimLoadShape{authorities: 26000, acknowledged: 20000, pending: 3000, rejected: 50, obsolete: 300}
	pending, obsolete := small.pending+large.pending, small.obsolete+large.obsolete
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// A warm pool, as a running replica has: a new YugabyteDB connection reads
	// the catalog on its first statements, which is connection cost, not claim
	// cost.
	connections := replicas*(mediaAuthorityDeliveryWorkers+2) + 2
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	statements := []struct {
		name string
		call func(*commodoredb.Queries) error
	}{
		{"claim", func(q *commodoredb.Queries) error {
			_, err := q.ClaimMediaAuthorityDeadlineDelivery(ctx, commodoredb.ClaimMediaAuthorityDeadlineDeliveryParams{
				LeaseMs: mediaAuthorityDeadlineDeliveryLease.Milliseconds(), BatchSize: int32(mediaAuthorityDeliveryWorkers),
			})
			return err
		}},
		{"obsolete sweep", func(q *commodoredb.Queries) error {
			_, err := q.SupersedeExpiredObsoleteMediaAuthorityDeliveries(ctx, mediaAuthorityQueueSweepBatch)
			return err
		}},
		{"expiry sweep", func(q *commodoredb.Queries) error {
			_, err := q.SettleExpiredMediaAuthorityDeliveries(ctx, mediaAuthorityQueueSweepBatch)
			return err
		}},
		{"queue stats", func(q *commodoredb.Queries) error {
			_, err := q.ListMediaAuthorityDeliveryStats(ctx)
			return err
		}},
	}
	seedClaimLoad(ctx, t, db, "claim-small-", cells, small)
	before := make([]claimLoadStorageReads, len(statements))
	if yugabyte {
		for i, statement := range statements {
			before[i] = explainClaimLoadStorageReads(ctx, t, db, statement.call)
		}
	}
	seedClaimLoad(ctx, t, db, "claim-load-", cells, large)
	if yugabyte {
		added := float64(large.rows())
		for i, statement := range statements {
			after := explainClaimLoadStorageReads(ctx, t, db, statement.call)
			t.Logf("%s storage reads: %.0f requests and %.0f rows over %d seeded rows, %.0f requests and %.0f rows after %d more",
				statement.name, before[i].requests, before[i].rows, small.rows(), after.requests, after.rows, large.rows())
			if grown := after.requests - before[i].requests; grown > added/claimLoadRowsPerReadRequest {
				t.Errorf("the %s made %.0f more storage read requests after %.0f queued and historical rows were added, more than one per %d rows: it reads per row or per authority",
					statement.name, grown, added, claimLoadRowsPerReadRequest)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}

	var (
		mu                     sync.Mutex
		delivered              = map[string]int{}
		inflight               = map[string]string{}
		claims, observations   []time.Duration
		failures               []string
		remaining              atomic.Int64
		superseded, staleClaim atomic.Int32
	)
	remaining.Store(int64(pending))
	q := commodoredb.New(db)
	replica := func() {
		server := &CommodoreServer{db: db, logger: logging.NewLogger()}
		var poll mediaAuthorityDeadlinePoll
		for remaining.Load() > 0 && ctx.Err() == nil {
			started := time.Now()
			rows, err := server.claimMediaAuthorityDeadlineDeliveries(ctx, mediaAuthorityDeliveryWorkers)
			elapsed := time.Since(started)
			mu.Lock()
			claims = append(claims, elapsed)
			if err != nil {
				failures = append(failures, "claim: "+err.Error())
			}
			mu.Unlock()
			if err != nil || len(rows) == 0 {
				// Replicas that find nothing back off as production does, but
				// the test does not wait out a long delay once the queue is
				// close to drained.
				delay, _ := poll.next(mediaAuthorityDeadlineDrain{err: err}, time.Now())
				select {
				case <-ctx.Done():
				case <-time.After(min(delay, 200*time.Millisecond)):
				}
				continue
			}
			poll.next(mediaAuthorityDeadlineDrain{claimed: len(rows)}, time.Now())
			var group sync.WaitGroup
			for _, row := range rows {
				if row.AuthorityVersion != 2 {
					staleClaim.Add(1)
				}
				key := fmt.Sprintf("%s/%d/%s", row.AuthorityID, row.AuthorityVersion, row.CellID)
				mu.Lock()
				delivered[key]++
				if holder, busy := inflight[row.CellID]; busy {
					t.Errorf("cell %s has %s and %s in flight together", row.CellID, holder, key)
				}
				inflight[row.CellID] = key
				mu.Unlock()
				group.Add(1)
				go func() {
					defer group.Done()
					time.Sleep(2 * time.Millisecond)
					mu.Lock()
					delete(inflight, row.CellID)
					mu.Unlock()
					if n, err := q.MarkMediaAuthorityDeliveryAcknowledged(ctx, commodoredb.MarkMediaAuthorityDeliveryAcknowledgedParams{AuthorityKind: row.AuthorityKind, AuthorityID: row.AuthorityID, AuthorityVersion: row.AuthorityVersion, CellID: row.CellID}); err != nil || n != 1 {
						t.Errorf("acknowledge %s: rows=%d err=%v", key, n, err)
						return
					}
					remaining.Add(-1)
				}()
			}
			group.Wait()
		}
	}
	// The observation runs every two seconds for the whole drain, several times
	// as often as replicas observing once a minute each would.
	observer := func() {
		for remaining.Load() > 0 && ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			started := time.Now()
			swept, err := authorityMetricQuery(ctx, func(ctx context.Context) (int64, error) {
				return q.SupersedeExpiredObsoleteMediaAuthorityDeliveries(ctx, mediaAuthorityQueueSweepBatch)
			})
			if err == nil {
				superseded.Add(int32(swept))
				_, err = authorityMetricQuery(ctx, func(ctx context.Context) (int64, error) {
					return q.SettleExpiredMediaAuthorityDeliveries(ctx, mediaAuthorityQueueSweepBatch)
				})
			}
			if err == nil {
				_, err = authorityMetricQuery(ctx, q.ListMediaAuthorityDeliveryStats)
			}
			mu.Lock()
			observations = append(observations, time.Since(started))
			if err != nil && ctx.Err() == nil {
				failures = append(failures, "observation: "+err.Error())
			}
			mu.Unlock()
		}
	}
	started := time.Now()
	var group sync.WaitGroup
	group.Add(1)
	go func() { defer group.Done(); observer() }()
	for range replicas {
		group.Add(1)
		go func() { defer group.Done(); replica() }()
	}
	group.Wait()
	drained := time.Since(started)
	if ctx.Err() != nil {
		t.Fatalf("queue did not drain: %d deliveries left after %s", remaining.Load(), drained)
	}
	for key, count := range delivered {
		if count != 1 {
			t.Errorf("%s delivered %d times", key, count)
		}
	}
	if len(delivered) != pending || staleClaim.Load() != 0 {
		t.Fatalf("delivered %d distinct deliveries (%d of a superseded version), want %d current", len(delivered), staleClaim.Load(), pending)
	}
	percentile := func(samples []time.Duration, p int) time.Duration {
		if len(samples) == 0 {
			return 0
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		return samples[min(len(samples)-1, len(samples)*p/100)]
	}
	claimP99, observationMax := percentile(claims, 99), percentile(observations, 100)
	t.Logf("replicas=%d pending=%d history=%d drained=%s claims=%d claim_median=%s claim_p99=%s claim_max=%s observations=%d observation_median=%s observation_max=%s superseded=%d failures=%d",
		replicas, pending, small.rows()+large.rows(), drained, len(claims), percentile(claims, 50), claimP99, percentile(claims, 100),
		len(observations), percentile(observations, 50), observationMax, superseded.Load(), len(failures))
	if len(failures) > 0 {
		t.Fatalf("%d claims or observations failed, first: %s", len(failures), failures[0])
	}
	if superseded.Load() != int32(obsolete) {
		t.Fatalf("the sweep settled %d obsolete deliveries, want %d", superseded.Load(), obsolete)
	}
	if claimP99 >= mediaAuthorityDeadlineClaimBudget {
		t.Fatalf("claim p99 %s is at its %s budget", claimP99, mediaAuthorityDeadlineClaimBudget)
	}
	if observationMax >= mediaAuthorityStatsTimeout {
		t.Fatalf("an observation took %s, at its %s budget", observationMax, mediaAuthorityStatsTimeout)
	}
}
