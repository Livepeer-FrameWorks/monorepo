package control

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Batched presence refresh.
//
// The refresh lane hands the repository several nodes at a time. Their report watermarks and copies are refreshed in
// one short transaction without row-lock skipping, and every statement in it is bounded by statement_timeout:
// YugabyteDB does not apply lock_timeout to a row-lock wait (TestRowLockWaitIsBoundedByStatementTimeout_RealYugabyte),
// so a row another transaction holds, such as the watermark of a node whose slow full write runs on another replica,
// ends the statement with 57014 once the timeout passes, and the batch fails. The stale-copy sweep of the refreshed
// nodes runs afterwards in its own transaction, bounded the same way, so a sweep that cannot run never takes back a
// refresh.
const (
	presenceStatementBase    = 2 * time.Second
	presenceStatementPerCopy = time.Millisecond
	presenceStatementMax     = 10 * time.Second
)

// presenceStatementTimeout is the statement_timeout of a presence transaction over the given number of copies: long
// enough for a healthy batch to finish, short enough that a held row costs seconds.
func presenceStatementTimeout(copies int) time.Duration {
	return min(presenceStatementBase+time.Duration(copies)*presenceStatementPerCopy, presenceStatementMax)
}

// RefreshNodesPresence refreshes last_seen_at and the inventory capture time of the copies the given nodes' unchanged
// snapshots still assert. A regular refresh also advances the node's report watermark, which only an older report
// fails (Stale); a warm refresh does neither that nor the sweep. Present counts each node's refreshed copies; the caller
// compares it with the copies it last made present and writes the snapshot again when one was deleted or orphaned.
func (r *artifactRepositoryDB) RefreshNodesPresence(ctx context.Context, nodes []state.NodePresenceRefresh) []state.NodePresenceResult {
	results := make([]state.NodePresenceResult, len(nodes))
	if db == nil {
		for i := range results {
			results[i].Err = sql.ErrConnDone
		}
		return results
	}
	order := make([]int, 0, len(nodes))
	for i, n := range nodes {
		if len(n.Artifacts) > 0 {
			order = append(order, i)
		}
	}
	// Node order keeps two batches that share nodes from taking their watermarks in opposite sequences.
	sort.SliceStable(order, func(a, b int) bool { return nodes[order[a]].NodeID < nodes[order[b]].NodeID })

	if len(order) == 0 {
		return results
	}
	if err := refreshPresencePart(ctx, nodes, order, results); err != nil {
		for _, i := range order {
			results[i] = state.NodePresenceResult{Err: err}
		}
	}

	var refreshed []int
	for _, i := range order {
		if !nodes[i].Warm && results[i].Err == nil && !results[i].Stale {
			refreshed = append(refreshed, i)
		}
	}
	if len(refreshed) == 0 {
		return results
	}
	if err := sweepStalePresencePart(ctx, nodes, refreshed); err != nil {
		controlLogger().WithError(err).WithFields(logging.Fields{"node_ids": strings.Join(presenceNodeIDs(nodes, refreshed), ",")}).
			Warn("Stale-copy sweep after a presence refresh failed; the next refresh runs it again")
	}
	return results
}

func presenceNodeIDs(nodes []state.NodePresenceRefresh, part []int) []string {
	ids := make([]string, 0, len(part))
	for _, i := range part {
		ids = append(ids, nodes[i].NodeID)
	}
	return ids
}

// presenceHead is the record whose report order and capture time stand for the node's snapshot.
func presenceHead(records []state.ArtifactRecord) state.ArtifactRecord {
	return sortedArtifactRecords(records)[0]
}

// refreshPresencePart refreshes one part of a batch in one transaction and fills its results.
func refreshPresencePart(ctx context.Context, nodes []state.NodePresenceRefresh, part []int, results []state.NodePresenceResult) error {
	copies := 0
	for _, i := range part {
		copies += len(nodes[i].Artifacts)
	}
	timeout := fmt.Sprintf("%dms", presenceStatementTimeout(copies).Milliseconds())
	return withInventoryBatchTx(ctx, presenceNodeIDs(nodes, part), inventoryDB(), func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		if err := q.SetLocalNodePresenceStatementTimeout(ctx, timeout); err != nil {
			return err
		}
		heads := make(map[int]state.ArtifactRecord, len(part))
		guard := foghorndb.AdvanceNodeArtifactReportWatermarksForRefreshParams{}
		for _, i := range part {
			results[i] = state.NodePresenceResult{}
			head := presenceHead(nodes[i].Artifacts)
			heads[i] = head
			if !nodes[i].Warm && head.ReportConnectionFence != 0 && head.ReportSeq != 0 {
				guard.NodeIds = append(guard.NodeIds, nodes[i].NodeID)
				guard.ConnectionFences = append(guard.ConnectionFences, head.ReportConnectionFence)
				guard.Seqs = append(guard.Seqs, head.ReportSeq)
			}
		}
		accepted := make(map[string]bool, len(guard.NodeIds))
		if len(guard.NodeIds) > 0 {
			ids, err := q.AdvanceNodeArtifactReportWatermarksForRefresh(ctx, guard)
			if err != nil {
				return err
			}
			for _, id := range ids {
				accepted[id] = true
			}
		}

		refresh := foghorndb.RefreshNodesArtifactPresenceParams{}
		for _, i := range part {
			n, head := nodes[i], heads[i]
			if !n.Warm && head.ReportConnectionFence != 0 && head.ReportSeq != 0 && !accepted[n.NodeID] {
				results[i].Stale = true
				continue
			}
			for _, a := range sortedArtifactRecords(n.Artifacts) {
				refresh.NodeIds = append(refresh.NodeIds, n.NodeID)
				refresh.ArtifactHashes = append(refresh.ArtifactHashes, a.ArtifactHash)
				refresh.ReportedAtMs = append(refresh.ReportedAtMs, head.ReportedAtMs)
			}
		}
		if len(refresh.NodeIds) == 0 {
			return nil
		}
		rows, err := q.RefreshNodesArtifactPresence(ctx, refresh)
		if err != nil {
			return err
		}
		present := make(map[string]int, len(rows))
		for _, row := range rows {
			present[row.NodeID] = int(row.Present)
		}
		for _, i := range part {
			if !results[i].Stale {
				results[i].Present = present[nodes[i].NodeID]
			}
		}
		return nil
	})
}

// sweepStalePresencePart orphans the copies of the part's nodes that no refresh has seen within the stale window and
// records their LOST transitions, in one transaction.
func sweepStalePresencePart(ctx context.Context, nodes []state.NodePresenceRefresh, part []int) error {
	ids := presenceNodeIDs(nodes, part)
	reportedAt := make(map[string]int64, len(part))
	for _, i := range part {
		reportedAt[nodes[i].NodeID] = presenceHead(nodes[i].Artifacts).ReportedAtMs
	}
	timeout := fmt.Sprintf("%dms", presenceStatementTimeout(0).Milliseconds())
	return withInventoryBatchTx(ctx, ids, inventoryDB(), func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		if err := q.SetLocalNodePresenceStatementTimeout(ctx, timeout); err != nil {
			return err
		}
		swept, err := q.OrphanStaleReportedArtifactNodesForNodes(ctx, ids)
		if err != nil {
			return err
		}
		lost := make(map[string][]lostRow)
		for _, row := range swept {
			lost[row.NodeID] = append(lost[row.NodeID], lostRow{hash: row.ArtifactHash, role: row.Role})
		}
		for _, nodeID := range ids {
			if rows := lost[nodeID]; len(rows) > 0 {
				if err := emitLost(ctx, tx, nodeID, rows, reportedAt[nodeID]); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
