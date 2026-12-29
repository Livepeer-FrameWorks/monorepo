package control

import (
	"context"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// replacedVersionFanoutStore is the durable record of replaced versions still
// to be told to this cell's nodes and the peer cells.
type replacedVersionFanoutStore interface {
	ListReplacedVersionKeysStored(ctx context.Context, rowLimit int32) ([]foghorndb.ListReplacedVersionKeysStoredRow, error)
	ResolveReplacedVersionKey(ctx context.Context, arg foghorndb.ResolveReplacedVersionKeyParams) (int64, error)
	ListReplacedVersionFanouts(ctx context.Context, arg foghorndb.ListReplacedVersionFanoutsParams) ([]foghorndb.ListReplacedVersionFanoutsRow, error)
	SettleReplacedVersionFanout(ctx context.Context, arg foghorndb.SettleReplacedVersionFanoutParams) error
}

var replacedVersionFanouts = func() replacedVersionFanoutStore {
	if db == nil {
		return nil
	}
	return foghorndb.New(db)
}

// replacedVersionFanoutBackoff is the wait before a fan-out that could not
// finish runs again.
const replacedVersionFanoutBackoff = time.Minute

// tellCellNodesOfReplacedVersion keeps this cell's node copies of the previous
// version out of routing and tells the nodes to drop them, except keepNodeID,
// whose copy is the new version. The drop ledger tells a node it cannot reach
// again; complete is false when a node that may need the drop got no ledger
// row, so the fan-out passes again.
var tellCellNodesOfReplacedVersion = func(ctx context.Context, hash, tenantID, keepNodeID string, size uint64, objectVersion string) (failures map[string]error, complete bool) {
	state.DefaultManager().MarkArtifactVersionReplaced(hash, keepNodeID, size, objectVersion)
	return sendReplacedChapterToClusterNodes(ctx, hash, tenantID, keepNodeID, size, objectVersion)
}

// ReplacedVersionFanout is one replaced version still to be told, as recorded
// in the transaction that made it current.
type ReplacedVersionFanout struct {
	Hash, TenantID, KeepNodeID string
	SizeBytes                  uint64
	ObjectVersion              string
	NodesTold                  bool
}

// RunReplacedVersionFanout tells this cell's nodes (until each that may need
// the drop has a ledger row) and the peer cells of the replaced version, and
// records how far that got: done once both are, still pending otherwise (a
// node that could not be judged, a peer set not known yet), so the next pass
// tries again. It returns the nodes that could not be told.
func RunReplacedVersionFanout(ctx context.Context, f ReplacedVersionFanout) map[string]error {
	var failures map[string]error
	if !f.NodesTold {
		failures, f.NodesTold = tellCellNodesOfReplacedVersion(ctx, f.Hash, f.TenantID, f.KeepNodeID, f.SizeBytes, f.ObjectVersion)
	}
	lastError := ""
	if !f.NodesTold {
		lastError = "nodes of this cell not all told yet"
	}
	if fn := replacedVersionPeerNotifier.Load(); fn != nil && !(*fn)(ctx, f.TenantID, f.Hash, f.SizeBytes, f.ObjectVersion) {
		lastError = strings.TrimPrefix(lastError+"; peer cells not recorded yet", "; ")
	}
	store := replacedVersionFanouts()
	if store == nil {
		return failures
	}
	if err := store.SettleReplacedVersionFanout(ctx, foghorndb.SettleReplacedVersionFanoutParams{
		ArtifactHash: f.Hash, NodesTold: f.NodesTold, LastError: lastError,
		CurrentSizeBytes: int64(f.SizeBytes), CurrentObjectVersion: f.ObjectVersion, //nolint:gosec // artifact sizes fit int64
	}); err != nil {
		controlLogger().WithError(err).WithFields(logging.Fields{"artifact_hash": f.Hash}).
			Warn("Could not record the fan-out of a replaced version; it runs again")
	}
	return failures
}

// RunReplacedVersionFanouts runs the fan-outs still pending: one recorded by a
// replace whose process stopped before telling, one that waited for a chapter's
// new object to be stored, one that waited for the peer set. Returns how many
// ran.
func RunReplacedVersionFanouts(ctx context.Context) int {
	store := replacedVersionFanouts()
	if store == nil {
		return 0
	}
	resolveStoredReplacedVersionKeys(ctx, store)
	rows, err := store.ListReplacedVersionFanouts(ctx, foghorndb.ListReplacedVersionFanoutsParams{
		BackoffSeconds: int32(replacedVersionFanoutBackoff / time.Second), RowLimit: 100,
	})
	if err != nil {
		controlLogger().WithError(err).Warn("Could not list the replaced versions still to be told")
		return 0
	}
	for _, row := range rows {
		RunReplacedVersionFanout(ctx, ReplacedVersionFanout{
			Hash: row.ArtifactHash, TenantID: row.TenantID, KeepNodeID: row.KeepNodeID,
			SizeBytes: uint64(row.CurrentSizeBytes), ObjectVersion: row.CurrentObjectVersion, NodesTold: row.NodesTold, //nolint:gosec // stored sizes are positive
		})
	}
	return len(rows)
}

// resolveStoredReplacedVersionKeys gives each chapter finalized again whose
// new object is stored since the version of that object, so its fan-out runs.
func resolveStoredReplacedVersionKeys(ctx context.Context, store replacedVersionFanoutStore) {
	stored, err := store.ListReplacedVersionKeysStored(ctx, 100)
	if err != nil {
		controlLogger().WithError(err).Warn("Could not list the replaced chapter versions stored since")
		return
	}
	for _, row := range stored {
		if _, err := store.ResolveReplacedVersionKey(ctx, foghorndb.ResolveReplacedVersionKeyParams{
			ArtifactHash: row.ArtifactHash, CurrentObjectVersion: ObjectVersion(row.MediaKey), CurrentSizeBytes: row.CurrentSizeBytes,
		}); err != nil {
			controlLogger().WithError(err).WithField("artifact_hash", row.ArtifactHash).
				Warn("Could not record the stored version of a replaced chapter")
		}
	}
}

// ReplaceArtifactVersion runs a just-recorded fan-out: this cell's nodes are
// told before it returns, with the nodes that could not be told, and the peer
// cells in the background.
func ReplaceArtifactVersion(ctx context.Context, f ReplacedVersionFanout) map[string]error {
	failures, complete := tellCellNodesOfReplacedVersion(ctx, f.Hash, f.TenantID, f.KeepNodeID, f.SizeBytes, f.ObjectVersion)
	f.NodesTold = complete
	go func() {
		peerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replacedVersionPeerTimeout)
		defer cancel()
		RunReplacedVersionFanout(peerCtx, f)
	}()
	return failures
}

// TellCellNodesOfReplacedVersion is tellCellNodesOfReplacedVersion for a peer
// cell told of its origin's replace: complete is false while a node that may
// need the drop has no ledger row, so the peer answers its origin with an
// error and is told again.
func TellCellNodesOfReplacedVersion(ctx context.Context, hash, tenantID, keepNodeID string, size uint64, objectVersion string) (map[string]error, bool) {
	return tellCellNodesOfReplacedVersion(ctx, hash, tenantID, keepNodeID, size, objectVersion)
}
