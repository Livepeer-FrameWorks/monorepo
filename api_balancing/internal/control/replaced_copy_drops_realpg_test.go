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
		ArtifactHashes: []string{hash, "unknownhash"}, TotalSizes: []int64{8192, 5},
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
