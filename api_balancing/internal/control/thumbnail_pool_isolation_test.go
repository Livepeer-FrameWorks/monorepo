package control

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// remoteLeaderRoundTrip is one statement of a replica whose database leader is on another continent.
const remoteLeaderRoundTrip = 115 * time.Millisecond

// distantDatabase answers every statement after one round trip, from canned rows keyed by sqlc query name. A
// statement without rows here reports no rows, or one affected row.
type distantDatabase struct {
	roundTrips atomic.Int64
}

var sqlcQueryName = regexp.MustCompile(`-- name: (\w+)`)

func (d *distantDatabase) roundTrip(ctx context.Context) error {
	d.roundTrips.Add(1)
	timer := time.NewTimer(remoteLeaderRoundTrip)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *distantDatabase) Connect(context.Context) (driver.Conn, error) {
	return &distantConn{database: d}, nil
}
func (d *distantDatabase) Driver() driver.Driver { return nil }

type distantConn struct{ database *distantDatabase }

func (c *distantConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not used")
}
func (c *distantConn) Close() error { return nil }
func (c *distantConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *distantConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return distantTx{c.database}, c.database.roundTrip(ctx)
}

type distantTx struct{ database *distantDatabase }

func (tx distantTx) Commit() error { return tx.database.roundTrip(context.Background()) }

// Rollback answers at once: database/sql holds a mutex across it, and a goroutine waiting for a mutex keeps the
// bubble's clock from advancing.
func (tx distantTx) Rollback() error { return nil }

func (c *distantConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.database.roundTrip(ctx); err != nil {
		return nil, err
	}
	if name := sqlcQueryName.FindStringSubmatch(query); name != nil && name[1] == "VerifyThumbnailObjects" {
		return driver.RowsAffected(int64(len(thumbnailTestFiles))), nil
	}
	return driver.RowsAffected(1), nil
}

func (c *distantConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.database.roundTrip(ctx); err != nil {
		return nil, err
	}
	name := ""
	if match := sqlcQueryName.FindStringSubmatch(query); match != nil {
		name = match[1]
	}
	one := func(values ...driver.Value) *distantRows { return &distantRows{rows: [][]driver.Value{values}} }
	switch name {
	case "GetThumbnailAssignment":
		attempt := args[0].Value
		return one(attempt, "tenant-1", liveTestStreamID("stream-pool"), "node-1", "cluster-a", "assigned", attempt, time.Now().Add(time.Hour)), nil
	case "ListThumbnailObjects":
		rows := &distantRows{}
		for _, file := range thumbnailTestFiles {
			rows.rows = append(rows.rows, []driver.Value{file, "staging/" + file, "", "", int64(0), false})
		}
		return rows, nil
	case "ThumbnailParentTombstoned":
		return one(false), nil
	case "AcquireThumbnailPublishLease":
		return one(uuid.NewString()), nil
	case "LockPublishableThumbnailAttempt":
		return one(liveTestStreamID("stream-pool"), "tenant-1"), nil
	case "GetThumbnailActiveVersion":
		return one("previous-attempt"), nil
	case "UnprojectedThumbnailEligible":
		return one(true), nil
	case "LockDVRSegmentParent":
		return one("recording"), nil
	case "GetNextDVRSegmentSequence":
		return one(int64(1)), nil
	case "PreparePublisherAdmission":
		return one([]byte("{}")), nil
	}
	return &distantRows{}, nil
}

type distantRows struct{ rows [][]driver.Value }

func (r *distantRows) Columns() []string {
	if len(r.rows) == 0 {
		return nil
	}
	return make([]string, len(r.rows[0]))
}
func (r *distantRows) Close() error { return nil }
func (r *distantRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

var thumbnailTestFiles = []string{"poster.jpg", "sprite.jpg", "sprite.vtt"}

// setupLiveThumbnailNode makes node-1 the producer of the named live streams, with an object store that answers at
// once. A stream's thumbnail key is its liveTestStreamID.
func setupLiveThumbnailNode(t *testing.T, streams ...string) {
	t.Helper()
	setupArtifactTestDeps(t)
	identity.SetDefault(identity.NewResolver(identity.Config{
		RegistrySource: func(_ context.Context, name string) (identity.StreamIdentity, error) {
			return identity.StreamIdentity{InternalName: name, StreamID: liveTestStreamID(name), TenantID: "tenant-1", OriginClusterID: "cluster-a"}, nil
		},
	}))
	prevShared, prevLocal, prevRegister := platformSharedConfig.Load(), localClusterID, registerThumbnailServingCellFn
	platformSharedConfig.Store(&sync.Map{})
	AddPlatformSharedCluster("cluster-a")
	SetLocalClusterID("cluster-a")
	registerThumbnailServingCellFn = func(context.Context, string, string, string) (bool, error) { return true, nil }
	s3Client = &mockS3Client{promoteETag: "etag", headObjectInfoFn: func(context.Context, string) (bool, int64, string, error) { return true, 10, "etag", nil }}
	t.Cleanup(func() {
		platformSharedConfig.Store(prevShared)
		SetLocalClusterID(prevLocal)
		registerThumbnailServingCellFn = prevRegister
	})
	sm := state.DefaultManager()
	sm.SetNodeInfo("node-1", "n", true, nil, nil, "", "", nil)
	sm.SetNodeConnectionInfo(context.Background(), "node-1", "n", "", "cluster-a", nil)
	for _, name := range streams {
		sm.UpdateNodeStats(name, "node-1", 1, 1, 0, 0, false)
	}
}

// publishLiveThumbnails sends one upload request and its completion through the control handlers and reports whether
// the request was given its upload URLs.
func publishLiveThumbnails(name string, logger logging.Logger) bool {
	stream := &captureStream{}
	paths := make([]string, len(thumbnailTestFiles))
	for i, file := range thumbnailTestFiles {
		paths[i] = "/tmp/" + file
	}
	processThumbnailUploadRequest("request", &ipcpb.ThumbnailUploadRequest{InternalName: "live+" + name, FilePaths: paths},
		"node-1", ThumbnailStagedProtocolMin, stream, logger)
	response := stream.lastSent().GetThumbnailUploadResponse()
	if response.GetAttemptId() == "" {
		return false
	}
	processThumbnailUploaded(&ipcpb.ThumbnailUploaded{ThumbnailKey: response.GetThumbnailKey(), AttemptId: response.GetAttemptId()}, "node-1", logger)
	return true
}

func liveTestStreamID(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func quietLogger() logging.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

// usePools installs production-sized pools of the distant database for the test.
func usePools(t *testing.T, distant *distantDatabase) (foreground, background *sql.DB) {
	foregroundCfg, backgroundCfg, _ := database.BulkheadConfigs()
	foreground, background = sql.OpenDB(distant), sql.OpenDB(distant)
	foreground.SetMaxOpenConns(foregroundCfg.MaxOpenConns)
	foreground.SetMaxIdleConns(foregroundCfg.MaxIdleConns)
	background.SetMaxOpenConns(backgroundCfg.MaxOpenConns)
	background.SetMaxIdleConns(backgroundCfg.MaxIdleConns)
	liveCfg := database.LivePoolConfig()
	live := sql.OpenDB(distant)
	live.SetMaxOpenConns(liveCfg.MaxOpenConns)
	live.SetMaxIdleConns(liveCfg.MaxIdleConns)
	prevDB, prevBG, prevLive := db, bgDB, livePool
	SetDB(foreground)
	SetBackgroundDB(background)
	SetLiveDB(live)
	t.Cleanup(func() {
		SetDB(prevDB)
		SetBackgroundDB(prevBG)
		SetLiveDB(prevLive)
		_ = live.Close()
	})
	return foreground, background
}

// Every round trip of a publication holds a connection, so its cost decides how many a cell far from its database
// leader can publish.
func TestLiveThumbnailPublicationRoundTrips(t *testing.T) {
	setupLiveThumbnailNode(t, "stream-pool")
	synctest.Test(t, func(t *testing.T) {
		resetControlLanes(t)
		distant := &distantDatabase{}
		foreground, background := usePools(t, distant)
		defer foreground.Close()
		defer background.Close()
		if !publishLiveThumbnails("stream-pool", quietLogger()) {
			t.Fatal("upload request was not answered")
		}
		t.Logf("one live publication of %d files: %d round trips, %s of connection time", len(thumbnailTestFiles), distant.roundTrips.Load(), time.Duration(distant.roundTrips.Load())*remoteLeaderRoundTrip)
		if got := distant.roundTrips.Load(); got > 31 {
			t.Errorf("one live publication cost %d round trips, want at most 31", got)
		}
	})
}

// Background jobs that hold every background connection must not keep live thumbnails from being published.
func TestLiveThumbnailsPublishWhileBackgroundJobsHoldTheirPool(t *testing.T) {
	setupLiveThumbnailNode(t, "stream-pool")
	synctest.Test(t, func(t *testing.T) {
		resetControlLanes(t)
		foreground, background := usePools(t, &distantDatabase{})
		defer foreground.Close()
		defer background.Close()
		for range background.Stats().MaxOpenConnections {
			conn, err := background.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
		}
		started := time.Now()
		if !publishLiveThumbnails("stream-pool", quietLogger()) {
			t.Fatalf("a live upload request was dropped after %s because background jobs held their connections", time.Since(started))
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("a live thumbnail set took %s while background jobs held their connections", elapsed)
		}
	})
}

// 90 live thumbnail publications a minute next to the segment records of 20 recordings with 6 s segments must not make a viewer or a
// publisher wait for a connection past its budget, nor take every background connection.
func TestThumbnailPublicationLeavesViewersAndPublishersHeadroom(t *testing.T) {
	setupLiveThumbnailNode(t, "stream-pool")
	// sql.Result locks the connection it came from. On one processor the caller reads it before the next user of
	// that connection starts a round trip, so no goroutine waits on the lock while the bubble's clock should advance.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	synctest.Test(t, func(t *testing.T) {
		resetControlLanes(t)
		foreground, background := usePools(t, &distantDatabase{})
		defer foreground.Close()
		defer background.Close()
		const runFor = 3 * time.Minute
		ctx := t.Context()
		logger := quietLogger()

		var work sync.WaitGroup
		every := func(interval time.Duration, do func()) {
			work.Go(func() {
				for started := time.Now(); time.Since(started) < runFor; time.Sleep(interval) {
					work.Go(do)
				}
			})
		}
		var requested, published atomic.Int64
		every(time.Minute/90, func() {
			requested.Add(1)
			if publishLiveThumbnails("stream-pool", logger) {
				published.Add(1)
			}
		})
		readForeground := func(ctx context.Context, statements int) error {
			for range statements {
				if _, err := foreground.ExecContext(ctx, "SELECT 1"); err != nil {
					return err
				}
			}
			return nil
		}
		var segment atomic.Int64
		var segmentsFailed atomic.Int64
		every(300*time.Millisecond, func() {
			segCtx, cancel := context.WithTimeout(ctx, recordDVRSegmentTimeout)
			defer cancel()
			select {
			case dvrSegmentRecordLane <- struct{}{}:
			case <-segCtx.Done():
				segmentsFailed.Add(1)
				return
			}
			n := segment.Add(1)
			// The owner and the recording node are read before the ledger transaction.
			err := readForeground(segCtx, 2)
			if err == nil {
				_, _, _, err = InsertDVRSegment(segCtx, "tenant-1", fmt.Sprintf("dvr-%d", n%20), fmt.Sprintf("seg-%d.ts", n), "key", n*6000, (n+1)*6000, 6000, false)
			}
			<-dvrSegmentRecordLane
			// The upload report that follows reads the owner and the holder, marks the row and reads the progress.
			if err == nil {
				err = readForeground(segCtx, 4)
			}
			if err != nil {
				segmentsFailed.Add(1)
			}
		})

		type admissions struct {
			mu     sync.Mutex
			times  []time.Duration
			failed int
			first  error
		}
		admit := func(into *admissions, budget time.Duration, do func(context.Context) error) func() {
			return func() {
				started := time.Now()
				admitCtx, cancel := context.WithTimeout(ctx, budget)
				defer cancel()
				err := do(admitCtx)
				into.mu.Lock()
				defer into.mu.Unlock()
				into.times = append(into.times, time.Since(started))
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					into.failed++
					if into.first == nil {
						into.first = err
					}
				}
			}
		}
		var viewers, publishers, jobs admissions
		queries := foghorndb.New(foreground)
		every(100*time.Millisecond, admit(&viewers, time.Second, func(ctx context.Context) error {
			_, err := queries.GetLocalPlacementAuthorityPairByInternalName(ctx, foghorndb.GetLocalPlacementAuthorityPairByInternalNameParams{TenantID: "tenant-1", InternalName: "stream-pool"})
			return err
		}))
		every(500*time.Millisecond, admit(&publishers, mist.PublisherResponseTimeout, func(ctx context.Context) error {
			if _, err := queries.GetPublisherAuthorityPreflight(ctx, foghorndb.GetPublisherAuthorityPreflightParams{NodeID: "node-1", TriggerUuid: uuid.NewString()}); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			_, err := queries.PreparePublisherAdmission(ctx, []byte("{}"))
			return err
		}))
		every(500*time.Millisecond, admit(&jobs, 5*time.Second, func(ctx context.Context) error {
			var one int
			return background.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		}))
		work.Wait()

		for name, group := range map[string]*admissions{"viewer": &viewers, "publisher": &publishers, "background job": &jobs} {
			slices.Sort(group.times)
			p99 := group.times[len(group.times)*99/100]
			t.Logf("%s: %d admitted of %d, p99 %s", name, len(group.times)-group.failed, len(group.times), p99)
			if group.failed > 0 {
				t.Errorf("%d of %d %s requests ran out of their budget; first: %v", group.failed, len(group.times), name, group.first)
			}
		}
		if segmentsFailed.Load() > 0 {
			t.Errorf("%d of %d segment records failed", segmentsFailed.Load(), segment.Load())
		}
		stats := foreground.Stats()
		t.Logf("thumbnails: %d of %d requests given upload URLs; foreground pool waits %d for %s", published.Load(), requested.Load(), stats.WaitCount, stats.WaitDuration)
		if published.Load()*10 < requested.Load()*9 {
			t.Errorf("only %d of %d thumbnail requests were served", published.Load(), requested.Load())
		}
	})
}

// resetControlLanes gives the test lanes of its own: a synctest bubble only advances past waits on channels made in it.
func resetControlLanes(t *testing.T) {
	prevSegments, prevThumbnails, prevLive := dvrSegmentRecordLane, thumbnailDatabaseLane, liveThumbnailDatabaseLane
	dvrSegmentRecordLane = make(chan struct{}, cap(prevSegments))
	thumbnailDatabaseLane = make(chan struct{}, cap(prevThumbnails))
	liveThumbnailDatabaseLane = make(chan struct{}, cap(prevLive))
	t.Cleanup(func() {
		dvrSegmentRecordLane, thumbnailDatabaseLane, liveThumbnailDatabaseLane = prevSegments, prevThumbnails, prevLive
	})
}
