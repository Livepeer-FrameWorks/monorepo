package control

import (
	"context"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
)

type supersededChapterCopyLister interface {
	ListSupersededChapterCopies(ctx context.Context, arg foghorndb.ListSupersededChapterCopiesParams) ([]foghorndb.ListSupersededChapterCopiesRow, error)
}

// ReconcileSupersededChapterCopies runs after a node's artifact report is
// durable. A node that was offline while a chapter was finalized again on
// another node missed the delete of the previous version; its report still
// names that copy at the old size. Every such copy is returned, so routing
// skips it, and the node is told again to drop it on each report until it is
// gone. The request names the current size and stored object, so the node
// drops only that copy and can still finalize the chapter again later.
func ReconcileSupersededChapterCopies(ctx context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact) (map[string]uint64, bool) {
	if db == nil {
		return nil, false
	}
	return reconcileSupersededChapterCopies(ctx, foghorndb.New(db), nodeID, artifacts, fanOutSendVod)
}

func reconcileSupersededChapterCopies(ctx context.Context, q supersededChapterCopyLister, nodeID string, artifacts []*ipcpb.StoredArtifact,
	send func(string, *ipcpb.VodDeleteRequest) error) (map[string]uint64, bool) {
	reported := make(map[string]uint64, len(artifacts))
	params := foghorndb.ListSupersededChapterCopiesParams{NodeID: nodeID}
	for _, a := range artifacts {
		hash, size := a.GetClipHash(), a.GetSizeBytes()
		if hash == "" || size == 0 || a.GetArtifactType() != ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD {
			continue
		}
		if _, seen := reported[hash]; seen {
			continue
		}
		reported[hash] = size
		params.ArtifactHashes = append(params.ArtifactHashes, hash)
		params.ReportedSizes = append(params.ReportedSizes, int64(size))
	}
	if len(reported) == 0 {
		return nil, true
	}
	rows, err := q.ListSupersededChapterCopies(ctx, params)
	if err != nil {
		controlLogger().WithError(err).WithField("node_id", nodeID).
			Warn("Could not check the node's chapter copies against their current versions")
		return nil, false
	}
	superseded := make(map[string]uint64, len(rows))
	for _, row := range rows {
		superseded[row.ArtifactHash] = reported[row.ArtifactHash]
		fields := logging.Fields{
			"node_id": nodeID, "artifact_hash": row.ArtifactHash,
			"node_size_bytes": reported[row.ArtifactHash], "current_size_bytes": row.CurrentSizeBytes,
		}
		requestID := uuid.NewString()
		// A copy of another size goes by its size; one of the current size
		// is a previous version only while a drop naming the new stored object
		// is unanswered, and that drop is told again.
		version := row.OpenObjectVersion
		recordReplacedCopyDropTold(ctx, nodeID, row.ArtifactHash, requestID, uint64(row.CurrentSizeBytes), version)
		if err := send(nodeID, &ipcpb.VodDeleteRequest{
			VodHash: row.ArtifactHash, RequestId: requestID, CurrentSizeBytes: uint64(row.CurrentSizeBytes), CurrentObjectVersion: version,
		}); err != nil {
			controlLogger().WithError(err).WithFields(fields).
				Warn("Could not tell the node to drop a previous version of a chapter")
			continue
		}
		controlLogger().WithFields(fields).
			Info("Told the node to drop a previous version of a chapter")
	}
	return superseded, true
}
