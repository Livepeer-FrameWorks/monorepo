//go:build schema_verify

package control

import (
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// The drop ledger records each telling and each answer per node, sends a
// refused or unanswered telling again only once its backoff passed and only
// while its version is current, and a node's relay caches of a previous
// version are found from its report.
func TestReplacedCopyDropLedgerAndRelayCaches_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	const hash = "replacedcopydropledger0000000001"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, size_bytes, format)
		VALUES ($1, 'vod', $2::uuid, 'ready', 8192, 'mkv')`, hash, domainTenant)
	q := foghorndb.New(conn)

	recordReplacedCopyDropTold(t.Context(), "edge-a", hash, "req-1", 8192, "")
	recordReplacedCopyDropTold(t.Context(), "edge-b", hash, "req-1", 8192, "")
	recordReplacedCopyDropTold(t.Context(), "edge-a", hash, "req-2", 8192, "")
	HandleVodVersionDropResult(t.Context(), "edge-b", &ipcpb.VodVersionDropResult{
		RequestId: "req-1", VodHash: hash, CurrentSizeBytes: 8192, Outcome: ipcpb.VodVersionDropResult_OUTCOME_DROPPED, FreedBytes: 4096,
	})
	// An answer about another version than the recorded one changes nothing.
	HandleVodVersionDropResult(t.Context(), "edge-a", &ipcpb.VodVersionDropResult{
		RequestId: "req-0", VodHash: hash, CurrentSizeBytes: 4096, Outcome: ipcpb.VodVersionDropResult_OUTCOME_NOT_HELD,
	})
	// A node that found and dropped a previous version itself has a row too.
	HandleVodVersionDropResult(t.Context(), "edge-c", &ipcpb.VodVersionDropResult{
		VodHash: hash, CurrentSizeBytes: 8192, Outcome: ipcpb.VodVersionDropResult_OUTCOME_REFUSED, Reason: "lease held", RelayCacheBytes: 64,
	})

	rows, err := q.ListInspectedReplacedCopyDrops(t.Context(), foghorndb.ListInspectedReplacedCopyDropsParams{TenantID: domainTenant, ArtifactHash: hash})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]foghorndb.ListInspectedReplacedCopyDropsRow{}
	for _, r := range rows {
		got[r.NodeID] = r
	}
	if a := got["edge-a"]; a.Outcome != "told" || a.TellCount != 2 || a.CurrentSizeBytes != 8192 || a.AnsweredAt.Valid {
		t.Fatalf("edge-a = %+v, want told twice and unanswered", a)
	}
	if b := got["edge-b"]; b.Outcome != "dropped" || !b.AnsweredAt.Valid {
		t.Fatalf("edge-b = %+v, want dropped", b)
	}
	if c := got["edge-c"]; c.Outcome != "refused" || c.Reason != "lease held" || c.RelayCacheBytes != 64 || c.TellCount != 0 {
		t.Fatalf("edge-c = %+v, want its own refusal recorded", c)
	}

	// Nothing is sent again before its backoff.
	retell := func() []string {
		t.Helper()
		out, listErr := q.ListReplacedCopyDropsToRetell(t.Context(), foghorndb.ListReplacedCopyDropsToRetellParams{
			NodeIds: []string{"edge-a", "edge-b", "edge-c"}, BaseBackoffSeconds: 60, RowLimit: 10,
		})
		if listErr != nil {
			t.Fatal(listErr)
		}
		var nodes []string
		for _, r := range out {
			nodes = append(nodes, r.NodeID)
		}
		return nodes
	}
	if nodes := retell(); len(nodes) != 0 {
		t.Fatalf("sent again before the backoff: %v", nodes)
	}
	exec(`UPDATE foghorn.replaced_copy_drops SET told_at = NOW() - INTERVAL '5 minutes' WHERE artifact_hash = $1`, hash)
	if nodes := retell(); len(nodes) != 2 || nodes[0] == "edge-b" || nodes[1] == "edge-b" {
		t.Fatalf("sent again to %v, want the unanswered edge-a and the refusing edge-c, never the node that dropped", nodes)
	}
	// Another current version ends the old tellings.
	exec(`UPDATE foghorn.artifacts SET size_bytes = 9000 WHERE artifact_hash = $1`, hash)
	if nodes := retell(); len(nodes) != 0 {
		t.Fatalf("sent again for a version that is no longer current: %v", nodes)
	}
	recordReplacedCopyDropTold(t.Context(), "edge-b", hash, "req-3", 9000, "")
	if b := mustDrop(t, q, hash, "edge-b"); b.Outcome != "told" || b.TellCount != 1 || b.CurrentSizeBytes != 9000 {
		t.Fatalf("edge-b after the next replace = %+v, want a fresh telling for 9000 bytes", b)
	}

	// A drop still open for a node names the new stored object, so a same-size
	// whole copy there stays superseded. The drop the node's report of a
	// cache of another size causes names that object too, and does not clear it.
	recordReplacedCopyDropTold(t.Context(), "edge-b", hash, "req-4", 9000, "v9")
	prevSend := fanOutSendVod
	t.Cleanup(func() { fanOutSendVod = prevSend })
	var sentDrops []*ipcpb.VodDeleteRequest
	fanOutSendVod = func(_ string, req *ipcpb.VodDeleteRequest) error {
		sentDrops = append(sentDrops, req)
		return nil
	}
	reconcileSupersededRelayCaches(t.Context(), "edge-b", []*ipcpb.RelayCachedAsset{
		{AssetType: "vod", AssetHash: hash, TotalSizeBytes: 8192, CachedBytes: 64},
	})
	var openVersion string
	var openTells int
	if err := conn.QueryRowContext(t.Context(), `SELECT current_object_version, tell_count FROM foghorn.replaced_copy_drops
		WHERE artifact_hash = $1 AND node_id = 'edge-b'`, hash).Scan(&openVersion, &openTells); err != nil {
		t.Fatal(err)
	}
	if openVersion != "v9" || openTells != 2 {
		t.Fatalf("edge-b's open drop after its cache of another size was told = version %q, %d tellings; want v9 kept, told twice", openVersion, openTells)
	}
	if len(sentDrops) != 1 || sentDrops[0].GetCurrentObjectVersion() != "v9" {
		t.Fatalf("drops sent for the cache = %v, want one naming v9", sentDrops)
	}
	// A telling that names no stored object keeps an open one of the same size
	// that names it, and a retell of a version the row no longer names
	// changes nothing.
	recordReplacedCopyDropTold(t.Context(), "edge-b", hash, "req-5", 9000, "")
	if err := conn.QueryRowContext(t.Context(), `SELECT current_object_version FROM foghorn.replaced_copy_drops
		WHERE artifact_hash = $1 AND node_id = 'edge-b'`, hash).Scan(&openVersion); err != nil || openVersion != "v9" {
		t.Fatalf("edge-b's drop after an unversioned telling = %q, %v; want v9 kept", openVersion, err)
	}
	if n, err := q.RetellReplacedCopyDrop(t.Context(), foghorndb.RetellReplacedCopyDropParams{
		ArtifactHash: hash, NodeID: "edge-b", RequestID: "req-6", CurrentSizeBytes: 9000, CurrentObjectVersion: "v8",
	}); err != nil || n != 0 {
		t.Fatalf("retell of a version the row no longer names changed %d rows, %v; want 0", n, err)
	}
	// A node on a Helmsman that ignores the object version keeps a same-size
	// copy and answers without a version: the versioned drop stays open, so the
	// copy stays out of routing and the node is told again until its update
	// drops it.
	HandleVodVersionDropResult(t.Context(), "edge-b", &ipcpb.VodVersionDropResult{
		VodHash: hash, RequestId: "req-5", CurrentSizeBytes: 9000, Outcome: ipcpb.VodVersionDropResult_OUTCOME_NOT_HELD,
	})
	if b := mustDrop(t, q, hash, "edge-b"); b.Outcome != "told" {
		t.Fatalf("edge-b's versioned drop after an answer naming no version = %+v, want it still told", b)
	}
	if n, err := q.RetellReplacedCopyDrop(t.Context(), foghorndb.RetellReplacedCopyDropParams{
		ArtifactHash: hash, NodeID: "edge-b", RequestID: "req-7", CurrentSizeBytes: 9000, CurrentObjectVersion: "v9",
	}); err != nil || n != 1 {
		t.Fatalf("retell of the version the row names changed %d rows, %v; want 1", n, err)
	}
	// The same for a peer cell's notice.
	notice := func(size int64, version string) int64 {
		t.Helper()
		n, err := q.RecordReplacedVersionPeerNotice(t.Context(), foghorndb.RecordReplacedVersionPeerNoticeParams{
			ArtifactHash: hash, PeerClusterID: "cell-us", TenantID: domainTenant, CurrentSizeBytes: size, CurrentObjectVersion: version,
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if notice(9000, "v9") != 1 || notice(9000, "") != 0 {
		t.Fatal("an unversioned peer notice replaced a versioned one of the same size")
	}
	if n, err := q.RetellReplacedVersionPeerNotice(t.Context(), foghorndb.RetellReplacedVersionPeerNoticeParams{
		ArtifactHash: hash, PeerClusterID: "cell-us", CurrentSizeBytes: 9000, CurrentObjectVersion: "v8",
	}); err != nil || n != 0 {
		t.Fatalf("retell of a peer notice the row no longer names changed %d rows, %v; want 0", n, err)
	}
	if notice(9100, "v10") != 1 {
		t.Fatal("a newer peer notice was not recorded")
	}

	// Relay caches: stored per node, found by artifact, and a cache of
	// another size than the current version is superseded.
	arg, _ := relayCacheParams([]*ipcpb.RelayCachedAsset{
		{AssetType: "vod", AssetHash: hash, TotalSizeBytes: 8192, CachedBytes: 64},
		{AssetType: "upload", AssetHash: "uploadhash", TotalSizeBytes: 10},
	})
	if err = replaceNodeRelayCaches(t.Context(), "edge-a", arg); err != nil {
		t.Fatal(err)
	}
	if err = replaceNodeRelayCaches(t.Context(), "edge-a", arg); err != nil {
		t.Fatalf("storing the same caches again: %v", err)
	}
	holders, err := q.ListRelayCacheHolderNodes(t.Context(), hash)
	if err != nil || len(holders) != 1 || holders[0] != "edge-a" {
		t.Fatalf("holders = %v, %v; want edge-a", holders, err)
	}
	superseded, err := q.ListSupersededRelayCaches(t.Context(), foghorndb.ListSupersededRelayCachesParams{
		NodeID: "edge-a", ArtifactHashes: []string{hash, "unknownhash"}, TotalSizes: []int64{8192, 5},
	})
	if err != nil || len(superseded) != 1 || superseded[0].ArtifactHash != hash || superseded[0].CurrentSizeBytes != 9000 {
		t.Fatalf("superseded = %+v, %v; want the 8192-byte cache of the 9000-byte version", superseded, err)
	}
	inspected, err := q.ListInspectedRelayCaches(t.Context(), foghorndb.ListInspectedRelayCachesParams{TenantID: domainTenant, ArtifactHash: hash})
	if err != nil || len(inspected) != 1 || inspected[0].TotalSizeBytes != 8192 || inspected[0].CachedBytes != 64 {
		t.Fatalf("inspected caches = %+v, %v", inspected, err)
	}
	emptyArg, _ := relayCacheParams(nil)
	if err := replaceNodeRelayCaches(t.Context(), "edge-a", emptyArg); err != nil {
		t.Fatal(err)
	}
	if holders, _ := q.ListRelayCacheHolderNodes(t.Context(), hash); len(holders) != 0 {
		t.Fatalf("holders after an empty report = %v", holders)
	}
}

func mustDrop(t *testing.T, q *foghorndb.Queries, hash, node string) foghorndb.ListInspectedReplacedCopyDropsRow {
	t.Helper()
	rows, err := q.ListInspectedReplacedCopyDrops(t.Context(), foghorndb.ListInspectedReplacedCopyDropsParams{TenantID: domainTenant, ArtifactHash: hash})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.NodeID == node {
			return r
		}
	}
	t.Fatalf("no drop row for %s", node)
	return foghorndb.ListInspectedReplacedCopyDropsRow{}
}

// The fan-out of a replaced version is durable from the transaction that made
// it current: a chapter finalized again waits for its new object, which
// tells its version once the chapter is synced, and the fan-out stays pending
// until it finishes. A newer replace takes the row over, and finishing the
// older one does not settle it.
func TestReplacedVersionFanoutIsDurable_RealPG(t *testing.T) {
	conn := startRealPG(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	const hash = "replacedversionfanout00000000001"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, size_bytes, format, sync_status, active_object_key)
		VALUES ($1, 'vod', $2::uuid, 'ready', 8192, 'mkv', 'pending', 'vod/t/h.mkv.att-1')`, hash, domainTenant)
	q := foghorndb.New(conn)
	if err := q.RecordReplacedVersionFanout(ctx, foghorndb.RecordReplacedVersionFanoutParams{
		ArtifactHash: hash, TenantID: domainTenant, KeepNodeID: "node-1", CurrentSizeBytes: 8192, State: "awaiting_key",
	}); err != nil {
		t.Fatal(err)
	}
	if stored, err := q.ListReplacedVersionKeysStored(ctx, 10); err != nil || len(stored) != 0 {
		t.Fatalf("stored before the sync = %+v, %v; want none", stored, err)
	}
	exec(`UPDATE foghorn.artifacts SET sync_status = 'synced', active_object_key = 'vod/t/h.mkv.att-2', size_bytes = 8200 WHERE artifact_hash = $1`, hash)
	stored, err := q.ListReplacedVersionKeysStored(ctx, 10)
	if err != nil || len(stored) != 1 || stored[0].MediaKey != "vod/t/h.mkv.att-2" || stored[0].CurrentSizeBytes != 8200 {
		t.Fatalf("stored after the sync = %+v, %v; want the new object at 8200 bytes", stored, err)
	}
	version := ObjectVersion(stored[0].MediaKey)
	if n, err := q.ResolveReplacedVersionKey(ctx, foghorndb.ResolveReplacedVersionKeyParams{
		ArtifactHash: hash, CurrentObjectVersion: version, CurrentSizeBytes: 8200,
	}); err != nil || n != 1 {
		t.Fatalf("resolve = %d, %v", n, err)
	}
	list := func(backoff int32) []foghorndb.ListReplacedVersionFanoutsRow {
		t.Helper()
		rows, err := q.ListReplacedVersionFanouts(ctx, foghorndb.ListReplacedVersionFanoutsParams{BackoffSeconds: backoff, RowLimit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := list(60); len(rows) != 1 || rows[0].CurrentObjectVersion != version || rows[0].KeepNodeID != "node-1" || rows[0].CurrentSizeBytes != 8200 || rows[0].NodesTold {
		t.Fatalf("pending = %+v, want the version at 8200 bytes keeping node-1", rows)
	}
	settle := func(v, lastError string) {
		t.Helper()
		if err := q.SettleReplacedVersionFanout(ctx, foghorndb.SettleReplacedVersionFanoutParams{
			ArtifactHash: hash, NodesTold: true, LastError: lastError, CurrentSizeBytes: 8200, CurrentObjectVersion: v,
		}); err != nil {
			t.Fatal(err)
		}
	}
	settle(version, "peer cells not recorded yet")
	if rows := list(60); len(rows) != 0 {
		t.Fatalf("pending inside the backoff = %+v, want none", rows)
	}
	if rows := list(0); len(rows) != 1 || !rows[0].NodesTold {
		t.Fatalf("pending after the backoff = %+v, want it with the nodes told", rows)
	}
	if err := q.RecordReplacedVersionFanout(ctx, foghorndb.RecordReplacedVersionFanoutParams{
		ArtifactHash: hash, TenantID: domainTenant, CurrentSizeBytes: 8200, CurrentObjectVersion: "v3", State: "pending",
	}); err != nil {
		t.Fatal(err)
	}
	settle(version, "")
	if rows := list(60); len(rows) != 1 || rows[0].CurrentObjectVersion != "v3" || rows[0].NodesTold {
		t.Fatalf("after finishing the older version = %+v, want the newer v3 still pending", rows)
	}
	settle("v3", "")
	if rows := list(0); len(rows) != 0 {
		t.Fatalf("after finishing v3 = %+v, want none", rows)
	}
}
