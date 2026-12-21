//go:build schema_verify

package control

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// latencyProxy forwards TCP connections to target and delays every chunk by oneWay in each direction,
// so each database round trip costs about twice oneWay, as it does between Foghorn and a remote
// tablet leader.
type latencyProxy struct {
	listener net.Listener
	target   string
	oneWay   time.Duration
	wg       sync.WaitGroup
	// deadlocks and serializations count the 40P01 and 40001 errors the database returned, including those
	// a transaction replay recovered from.
	deadlocks, serializations atomic.Int64
	// loseCommit, when set, fails the next COMMIT in one of the ways below, and is then cleared.
	loseCommit atomic.Int32
	// reusedAfterRefusal counts the refused connections the client went on to use.
	reusedAfterRefusal atomic.Int32
}

const (
	// loseCommitRequest drops the connection before the COMMIT reaches the database.
	loseCommitRequest = 1
	// loseCommitReply drops it once the database confirmed the COMMIT, before the client sees the reply.
	loseCommitReply = 2
	// refuseCommit sends the database ROLLBACK instead and answers with refusedCommitMessage under XX000, as
	// YugabyteDB answers a COMMIT it refuses. The connection stays open. The error is injected.
	refuseCommit = 3

	refusedCommitMessage = "Commit of transaction that requires restart is not allowed"
)

// pgMessage frames a protocol message: its type, its length including the length field, and its body.
func pgMessage(kind byte, body string) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(4+len(body))), body...)
}

func startLatencyProxy(t *testing.T, target string, oneWay time.Duration) *latencyProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &latencyProxy{listener: listener, target: target, oneWay: oneWay}
	p.wg.Add(1)
	go p.accept()
	t.Cleanup(func() {
		_ = listener.Close()
		p.wg.Wait()
	})
	return p
}

func (p *latencyProxy) accept() {
	defer p.wg.Done()
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.wg.Add(2)
		var awaitReply, refusing, refused atomic.Bool
		count := p.countConflicts()
		go p.pipe(server, client, func(chunk []byte) ([]byte, bool) {
			if chunk[0] != 'X' && refused.CompareAndSwap(true, false) { // 'X' closes the connection
				p.reusedAfterRefusal.Add(1)
			}
			if !bytes.Contains(chunk, []byte("commit\x00")) {
				return chunk, true
			}
			if p.loseCommit.CompareAndSwap(loseCommitRequest, 0) {
				return nil, false
			}
			if p.loseCommit.CompareAndSwap(loseCommitReply, 0) {
				awaitReply.Store(true)
			}
			if bytes.Equal(chunk, pgMessage('Q', "commit\x00")) && p.loseCommit.CompareAndSwap(refuseCommit, 0) {
				refusing.Store(true)
				return pgMessage('Q', "rollback\x00"), true
			}
			return chunk, true
		})
		ready := pgMessage('Z', "I")
		var rollbackReply []byte
		go p.pipe(client, server, func(chunk []byte) ([]byte, bool) {
			count(chunk)
			if refusing.Load() {
				if rollbackReply = append(rollbackReply, chunk...); !bytes.HasSuffix(rollbackReply, ready) {
					return nil, true
				}
				rollbackReply = nil
				refusing.Store(false)
				refused.Store(true)
				return append(pgMessage('E', "SERROR\x00VERROR\x00CXX000\x00M"+refusedCommitMessage+"\x00\x00"), ready...), true
			}
			return chunk, !awaitReply.Load() || !bytes.Contains(chunk, []byte("COMMIT\x00"))
		})
	}
}

type delayedChunk struct {
	data []byte
	due  time.Time
}

// countConflicts returns a scanner for one server-to-client stream. The SQLSTATE of an ErrorResponse is the field
// 'C', the code, and a zero byte; the scanner keeps the end of each chunk because a field may span two.
func (p *latencyProxy) countConflicts() func([]byte) {
	deadlock, serialization := []byte("C40P01\x00"), []byte("C40001\x00")
	var tail []byte
	return func(chunk []byte) {
		data := append(tail, chunk...)
		p.deadlocks.Add(int64(bytes.Count(data, deadlock)))
		p.serializations.Add(int64(bytes.Count(data, serialization)))
		tail = append([]byte(nil), data[max(0, len(data)-len(deadlock)+1):]...)
	}
}

// pipe copies src to dst, releasing each chunk oneWay after it was read, in order. observe sees every chunk first
// and returns what to forward; when it returns false, the connection is closed on both sides instead.
func (p *latencyProxy) pipe(dst, src net.Conn, observe func([]byte) ([]byte, bool)) {
	defer p.wg.Done()
	chunks := make(chan delayedChunk, 1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for c := range chunks {
			if wait := time.Until(c.due); wait > 0 {
				time.Sleep(wait)
			}
			if _, err := dst.Write(c.data); err != nil {
				break
			}
		}
		_ = dst.Close()
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			out, forward := observe(buf[:n])
			if !forward {
				_ = src.Close()
				_ = dst.Close()
				break
			}
			chunks <- delayedChunk{data: append([]byte(nil), out...), due: time.Now().Add(p.oneWay)}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = src.Close()
			}
			break
		}
	}
	close(chunks)
	<-done
}

func (p *latencyProxy) dsn(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	u.Host = p.listener.Addr().String()
	return u.String()
}

// TestArtifactReportsSurviveAFailoverUnderLatency_RealYugabyte moves 100 nodes, whose copies were live on the previous
// Foghorn replica, onto this replica at once, with every database round trip costing about 5 ms. Each node's first
// snapshot on this replica is written in full, and those writes queue behind each other for minutes. Throughout the
// backlog every copy's last_seen_at must stay inside the 90 s origin-liveness window, with margin, and the publisher
// preflight on the foreground pool must answer within its budget. The takeover itself must be quick: re-asserting
// copies that already exist unchanged costs one statement per node, not a transaction per artifact, so this replica
// writes every node within 30 s and changes made after the failover are not stuck behind the takeover.
func TestArtifactReportsSurviveAFailoverUnderLatency_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "artifact_report_failover", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	const (
		nodeCount       = 100
		artifactCount   = 100
		oneWayLatency   = 2500 * time.Microsecond
		reportInterval  = 10 * time.Second
		observeFor      = 150 * time.Second
		maxPresenceAge  = 60 * time.Second
		maxTakeover     = 30 * time.Second
		previousFence   = int64(4503599627370497)
		connectionFence = previousFence + 1
		tenantID        = "44444444-4444-4444-4444-444444444444"
	)
	ctx := context.Background()
	prefix := "failover-" + uuid.NewString()[:8]

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	proxy := startLatencyProxy(t, u.Host, oneWayLatency)
	slowDSN := proxy.dsn(t, dsn)

	foregroundCfg, backgroundCfg, inventoryCfg := database.BulkheadConfigs()
	openPool := func(cfg database.Config) *sql.DB {
		cfg.ServiceName = "foghorn"
		cfg.URL = slowDSN
		pool, err := database.Connect(cfg, logging.NewLogger())
		if err != nil {
			t.Fatalf("connect production-configured pool through the latency proxy: %v", err)
		}
		return pool
	}
	foregroundPool, backgroundPool, inventoryPool := openPool(foregroundCfg), openPool(backgroundCfg), openPool(inventoryCfg)
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(foregroundPool)
	SetBackgroundDB(backgroundPool)
	SetInventoryDB(inventoryPool)
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	// The previous replica's state: every node holds every artifact, refreshed just before the failover, and its
	// report watermark is at the previous connection's fence.
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5($3 || i), 'vod', $1::uuid, 'ready', 'stream-' || i
FROM generate_series(1, $2::int) AS i`, tenantID, artifactCount, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role, inventory_reported_at_ms, last_seen_at, last_emitted_version)
SELECT md5($3 || a), $3 || '-node-' || lpad(n::text, 3, '0'), '/data/vod/' || md5($3 || a) || '.mp4', 1048576, true, false, 'cache', 1, NOW(), 1
FROM generate_series(1, $2::int) AS a, generate_series(0, $1::int - 1) AS n`, nodeCount, artifactCount, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.node_artifact_report_watermark (node_id, connection_fence, seq)
SELECT $2 || '-node-' || lpad(n::text, 3, '0'), $3, 1000 FROM generate_series(0, $1::int - 1) AS n`, nodeCount, prefix, previousFence); err != nil {
		t.Fatal(err)
	}
	hashes := make([]string, 0, artifactCount)
	rows, err := admin.QueryContext(ctx, `SELECT md5($2 || i) FROM generate_series(1, $1::int) AS i ORDER BY i`, artifactCount, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := make([]*ipcpb.StoredArtifact, 0, len(hashes))
	for i, hash := range hashes {
		snapshot = append(snapshot, &ipcpb.StoredArtifact{
			ClipHash: hash, StreamName: fmt.Sprintf("stream-%d", i+1), FilePath: "/data/vod/" + hash + ".mp4",
			SizeBytes: 1048576, Format: "mp4", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, IsComplete: true,
		})
	}

	for i := range nodeCount {
		registerPlatformNodes(t, fmt.Sprintf("%s-node-%03d", prefix, i))
	}
	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	defer sm.Shutdown()

	var foregroundMu sync.Mutex
	var foregroundFailed, foregroundTotal int
	var slowest time.Duration
	var firstErr error
	var maxInventory atomic.Int64
	stop := make(chan struct{})
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if n := int64(inventoryPool.Stats().InUse); n > maxInventory.Load() {
					maxInventory.Store(n)
				}
			}
		}
	}()
	go func() {
		defer loops.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			started := time.Now()
			_, readErr := foghorndb.New(foregroundPool).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
				CredentialDigest: []byte(uuid.NewString()), NodeID: prefix + "-node-000", TriggerUuid: uuid.NewString(),
			})
			elapsed := time.Since(started)
			cancel()
			if errors.Is(readErr, sql.ErrNoRows) {
				readErr = nil
			}
			foregroundMu.Lock()
			foregroundTotal++
			if elapsed > slowest {
				slowest = elapsed
			}
			if readErr != nil {
				foregroundFailed++
				if firstErr == nil {
					firstErr = readErr
				}
			}
			foregroundMu.Unlock()
			time.Sleep(200 * time.Millisecond)
		}
	}()

	var writesMu sync.Mutex
	writes := make(map[string]int)
	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{Write: func(kind, result string, _ float64) {
		writesMu.Lock()
		writes[kind+"/"+result]++
		writesMu.Unlock()
	}})
	t.Cleanup(func() { state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{}) })

	started := time.Now()
	var worstAge float64
	var takeover time.Duration
	for seq := int64(1); time.Since(started) < observeFor; seq++ {
		for i := 0; i < nodeCount; i++ {
			order := state.ArtifactReportOrder{Fence: connectionFence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
			if err := sm.SetNodeArtifacts(fmt.Sprintf("%s-node-%03d", prefix, i), snapshot, order); err != nil {
				t.Fatalf("report seq %d not accepted: %v", seq, err)
			}
		}
		for deadline := time.Now().Add(reportInterval); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			var age sql.NullFloat64
			if err := admin.QueryRowContext(ctx, `
SELECT EXTRACT(EPOCH FROM NOW() - MIN(last_seen_at))::float8 FROM foghorn.artifact_nodes
WHERE node_id LIKE $1 || '-node-%' AND NOT COALESCE(is_orphaned, false)`, prefix).Scan(&age); err != nil {
				t.Fatal(err)
			}
			if age.Valid && age.Float64 > worstAge {
				worstAge = age.Float64
			}
			if takeover == 0 {
				var taken int
				if err := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.node_artifact_report_watermark WHERE node_id LIKE $1 || '-node-%' AND connection_fence = $2`,
					prefix, connectionFence).Scan(&taken); err != nil {
					t.Fatal(err)
				}
				if taken == nodeCount {
					takeover = time.Since(started)
				}
			}
		}
	}
	close(stop)
	loops.Wait()

	var written int
	if err := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.node_artifact_report_watermark WHERE node_id LIKE $1 || '-node-%' AND connection_fence = $2`,
		prefix, connectionFence).Scan(&written); err != nil {
		t.Fatal(err)
	}
	writesMu.Lock()
	t.Logf("after %s at %s per round trip: %d of %d nodes written by this replica (all within %s), worst presence age %.1fs, writes %v, max inventory connections %d",
		observeFor, 2*oneWayLatency, written, nodeCount, takeover.Round(time.Second), worstAge, writes, maxInventory.Load())
	writesMu.Unlock()

	if takeover == 0 || takeover > maxTakeover {
		t.Errorf("this replica took %s to write every taken-over node (0 = not within %s), want <= %s", takeover.Round(time.Second), observeFor, maxTakeover)
	}
	if worstAge >= maxPresenceAge.Seconds() {
		t.Errorf("a copy that was live before the failover went %.1fs without a presence refresh while first writes queued (want < %s)",
			worstAge, maxPresenceAge)
	}
	if got := maxInventory.Load(); got > int64(inventoryCfg.MaxOpenConns) {
		t.Errorf("inventory persistence held %d connections, want <= %d", got, inventoryCfg.MaxOpenConns)
	}
	if foregroundTotal == 0 || foregroundFailed > 0 || slowest >= mist.PublisherResponseTimeout {
		t.Errorf("publisher authority preflight during the failover backlog: %d of %d reads failed within %s, slowest %s, first error: %v",
			foregroundFailed, foregroundTotal, mist.PublisherResponseTimeout, slowest.Round(time.Millisecond), firstErr)
	}

	_ = foregroundPool.Close()
	_ = backgroundPool.Close()
	_ = inventoryPool.Close()
}
