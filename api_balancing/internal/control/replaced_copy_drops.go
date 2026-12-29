package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
)

// A replace of a VOD under its hash (a chapter finalized again, media an
// operator repaired) tells every node that may hold a previous version to
// drop it. Each telling is recorded per artifact and node in
// foghorn.replaced_copy_drops, the node answers each one
// (VodVersionDropResult), and a telling that was refused or not answered is
// sent again by the Foghorn the node is connected to, until the node answers
// dropped or not_held or the artifact's current version changes. Relay block
// caches are reported by each node (NodeLifecycleUpdate.relay_caches) and kept
// in foghorn.node_relay_caches, so a replace also reaches the nodes that hold
// only blocks of the artifact, and a node's cache of a previous version is
// told to go when the node reports it.

// replacedCopyDropStore is the part of foghorndb the drop ledger uses.
type replacedCopyDropStore interface {
	RecordReplacedCopyDropTold(ctx context.Context, arg foghorndb.RecordReplacedCopyDropToldParams) error
	RecordReplacedCopyDropAnswer(ctx context.Context, arg foghorndb.RecordReplacedCopyDropAnswerParams) (int64, error)
	ListReplacedCopyDropsToRetell(ctx context.Context, arg foghorndb.ListReplacedCopyDropsToRetellParams) ([]foghorndb.ListReplacedCopyDropsToRetellRow, error)
	RetellReplacedCopyDrop(ctx context.Context, arg foghorndb.RetellReplacedCopyDropParams) (int64, error)
	ListReplacedCopyDropNodesForVersion(ctx context.Context, arg foghorndb.ListReplacedCopyDropNodesForVersionParams) ([]string, error)
	ListRelayCacheHolderNodes(ctx context.Context, artifactHash string) ([]string, error)
	ListSupersededRelayCaches(ctx context.Context, arg foghorndb.ListSupersededRelayCachesParams) ([]foghorndb.ListSupersededRelayCachesRow, error)
}

// relayCacheWriter replaces a node's reported relay caches.
type relayCacheWriter interface {
	DeleteNodeRelayCaches(ctx context.Context, nodeID string) error
	InsertNodeRelayCaches(ctx context.Context, arg foghorndb.InsertNodeRelayCachesParams) error
}

var (
	// replacedCopyDrops returns the drop ledger, nil without a database.
	replacedCopyDrops = func() replacedCopyDropStore {
		if db == nil {
			return nil
		}
		return foghorndb.New(db)
	}
	// replaceNodeRelayCaches stores a node's relay caches in place of its
	// previous report.
	replaceNodeRelayCaches = func(ctx context.Context, nodeID string, arg foghorndb.InsertNodeRelayCachesParams) error {
		if db == nil {
			return nil
		}
		return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
			return writeNodeRelayCaches(ctx, foghorndb.New(tx), nodeID, arg)
		})
	}
	// localControlNodeIDs lists the nodes connected to this Foghorn.
	localControlNodeIDs = func() []string {
		registry.mu.RLock()
		defer registry.mu.RUnlock()
		ids := make([]string, 0, len(registry.conns))
		for id := range registry.conns {
			ids = append(ids, id)
		}
		return ids
	}
	// retellSendVod sends a drop request to a node connected to this Foghorn.
	retellSendVod = SendLocalVodDelete
)

// replacedCopyDropBackoff is the wait before a refused or unanswered drop
// request is sent again, per telling so far (at most ten).
const replacedCopyDropBackoff = time.Minute

// replacedCopyDropRetellInterval is how often this Foghorn looks for drop
// requests of its nodes to send again.
const replacedCopyDropRetellInterval = 30 * time.Second

func writeNodeRelayCaches(ctx context.Context, w relayCacheWriter, nodeID string, arg foghorndb.InsertNodeRelayCachesParams) error {
	if err := w.DeleteNodeRelayCaches(ctx, nodeID); err != nil {
		return fmt.Errorf("clear relay caches: %w", err)
	}
	if len(arg.ArtifactHashes) == 0 {
		return nil
	}
	arg.NodeID = nodeID
	if err := w.InsertNodeRelayCaches(ctx, arg); err != nil {
		return fmt.Errorf("store relay caches: %w", err)
	}
	return nil
}

// tellReplacedCopyDrop records and sends a node the request to drop what it
// holds of a previous version of hash. The telling is recorded first, so a
// node the request cannot reach now is told again once it is connected.
func tellReplacedCopyDrop(ctx context.Context, nodeID, hash, requestID string, currentSize uint64, objectVersion string) error {
	recordReplacedCopyDropTold(ctx, nodeID, hash, requestID, currentSize, objectVersion)
	return fanOutSendVod(nodeID, &ipcpb.VodDeleteRequest{
		VodHash: hash, RequestId: requestID, CurrentSizeBytes: currentSize, CurrentObjectVersion: objectVersion,
	})
}

func recordReplacedCopyDropTold(ctx context.Context, nodeID, hash, requestID string, currentSize uint64, objectVersion string) {
	store := replacedCopyDrops()
	if store == nil || currentSize == 0 {
		return
	}
	if err := store.RecordReplacedCopyDropTold(ctx, foghorndb.RecordReplacedCopyDropToldParams{
		ArtifactHash: hash, NodeID: nodeID, RequestID: requestID, CurrentSizeBytes: int64(currentSize), //nolint:gosec // artifact sizes fit int64
		CurrentObjectVersion: objectVersion,
	}); err != nil {
		controlLogger().WithError(err).WithFields(logging.Fields{"node_id": nodeID, "artifact_hash": hash}).
			Warn("Could not record a replaced-version drop request")
	}
}

// dropOutcomeNames maps a node's answer to the ledger's outcome.
var dropOutcomeNames = map[ipcpb.VodVersionDropResult_Outcome]string{
	ipcpb.VodVersionDropResult_OUTCOME_DROPPED:  "dropped",
	ipcpb.VodVersionDropResult_OUTCOME_NOT_HELD: "not_held",
	ipcpb.VodVersionDropResult_OUTCOME_REFUSED:  "refused",
}

// HandleVodVersionDropResult records a node's answer to a replaced-version
// drop request, or its report of a previous version it found and dropped
// itself. nodeID is the authenticated session's node, never the payload's.
func HandleVodVersionDropResult(ctx context.Context, nodeID string, r *ipcpb.VodVersionDropResult) {
	outcome, ok := dropOutcomeNames[r.GetOutcome()]
	if !ok || nodeID == "" || r.GetVodHash() == "" || r.GetCurrentSizeBytes() == 0 {
		return
	}
	fields := logging.Fields{
		"node_id": nodeID, "artifact_hash": r.GetVodHash(), "current_size_bytes": r.GetCurrentSizeBytes(),
		"outcome": outcome, "reason": r.GetReason(), "freed_bytes": r.GetFreedBytes(),
	}
	if outcome == "refused" {
		controlLogger().WithFields(fields).Warn("Node refused to drop a previous version of a VOD; it is told again")
	} else {
		controlLogger().WithFields(fields).Info("Node answered a replaced-version drop")
	}
	store := replacedCopyDrops()
	if store == nil {
		return
	}
	if _, err := store.RecordReplacedCopyDropAnswer(ctx, foghorndb.RecordReplacedCopyDropAnswerParams{
		ArtifactHash:         r.GetVodHash(),
		NodeID:               nodeID,
		CurrentSizeBytes:     int64(r.GetCurrentSizeBytes()), //nolint:gosec // artifact sizes fit int64
		CurrentObjectVersion: r.GetCurrentObjectVersion(),
		RequestID:            r.GetRequestId(),
		Outcome:              outcome,
		Reason:               truncateReason(r.GetReason()),
		HeldSizeBytes:        int64(r.GetHeldSizeBytes()),   //nolint:gosec // file sizes fit int64
		RelayCacheBytes:      int64(r.GetRelayCacheBytes()), //nolint:gosec // file sizes fit int64
	}); err != nil {
		controlLogger().WithError(err).WithFields(fields).Warn("Could not record a node's replaced-version drop answer")
	}
}

func truncateReason(reason string) string {
	const maxReason = 500
	if len(reason) > maxReason {
		return reason[:maxReason]
	}
	return reason
}

// RetellReplacedCopyDrops sends again the drop requests of this Foghorn's
// nodes that were refused or not answered, once their backoff passed.
// Returns how many were sent.
func RetellReplacedCopyDrops(ctx context.Context) int {
	store := replacedCopyDrops()
	nodes := localControlNodeIDs()
	if store == nil || len(nodes) == 0 {
		return 0
	}
	rows, err := store.ListReplacedCopyDropsToRetell(ctx, foghorndb.ListReplacedCopyDropsToRetellParams{
		NodeIds: nodes, BaseBackoffSeconds: int32(replacedCopyDropBackoff / time.Second), RowLimit: 200,
	})
	if err != nil {
		controlLogger().WithError(err).Warn("Could not list replaced-version drops to send again")
		return 0
	}
	sent := 0
	for _, row := range rows {
		requestID := uuid.NewString()
		size := uint64(row.CurrentSizeBytes) //nolint:gosec // stored sizes are positive
		fields := logging.Fields{"node_id": row.NodeID, "artifact_hash": row.ArtifactHash, "current_size_bytes": size,
			"previous_outcome": row.Outcome, "tell_count": row.TellCount}
		// The telling is counted only while the row still names the listed
		// version; a newer replace recorded since is left to its own telling.
		claimed, err := store.RetellReplacedCopyDrop(ctx, foghorndb.RetellReplacedCopyDropParams{
			ArtifactHash: row.ArtifactHash, NodeID: row.NodeID, RequestID: requestID,
			CurrentSizeBytes: row.CurrentSizeBytes, CurrentObjectVersion: row.CurrentObjectVersion,
		})
		if err != nil {
			controlLogger().WithError(err).WithFields(fields).Warn("Could not record a replaced-version drop told again")
			continue
		}
		if claimed == 0 {
			continue
		}
		if err := retellSendVod(row.NodeID, &ipcpb.VodDeleteRequest{
			VodHash: row.ArtifactHash, RequestId: requestID, CurrentSizeBytes: size, CurrentObjectVersion: row.CurrentObjectVersion,
		}); err != nil {
			controlLogger().WithError(err).WithFields(fields).Debug("Could not send a replaced-version drop again")
			continue
		}
		controlLogger().WithFields(fields).Info("Told a node again to drop a previous version of a VOD")
		sent++
	}
	return sent
}

// StartReplacedCopyDropRetells runs RetellReplacedCopyDrops, and the retell of
// the peer cells' pending replaced-version notices, until ctx ends.
func StartReplacedCopyDropRetells(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(replacedCopyDropRetellInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				passCtx, cancel := context.WithTimeout(ctx, replacedCopyDropRetellInterval)
				RetellReplacedCopyDrops(passCtx)
				RunReplacedVersionFanouts(passCtx)
				retellReplacedVersionPeers(passCtx)
				cancel()
			}
		}
	}()
}

// relayCacheReports remembers, per node, the relay caches last stored and
// when the node's caches were last checked against current versions.
var relayCacheReports = struct {
	mu        sync.Mutex
	stored    map[string]string
	checkedAt map[string]time.Time
	running   map[string]bool
}{stored: map[string]string{}, checkedAt: map[string]time.Time{}, running: map[string]bool{}}

// relayCacheRecheckInterval bounds how often an unchanged report is checked
// against current versions again.
const relayCacheRecheckInterval = time.Minute

// RecordNodeRelayCaches stores the relay caches a node reported when they
// changed, and tells the node to drop each VOD cache of a previous version.
// A node's reports are handled one at a time; one that arrives while the
// previous one runs is skipped, the next report carries the same caches.
func RecordNodeRelayCaches(ctx context.Context, nodeID string, caches []*ipcpb.RelayCachedAsset) {
	if nodeID == "" {
		return
	}
	now := time.Now()
	arg, signature := relayCacheParams(caches)
	relayCacheReports.mu.Lock()
	if relayCacheReports.running[nodeID] {
		relayCacheReports.mu.Unlock()
		return
	}
	changed := relayCacheReports.stored[nodeID] != signature
	recheck := now.Sub(relayCacheReports.checkedAt[nodeID]) >= relayCacheRecheckInterval
	if !changed && !recheck {
		relayCacheReports.mu.Unlock()
		return
	}
	relayCacheReports.running[nodeID] = true
	relayCacheReports.mu.Unlock()
	defer func() {
		relayCacheReports.mu.Lock()
		delete(relayCacheReports.running, nodeID)
		relayCacheReports.mu.Unlock()
	}()

	if changed {
		if err := replaceNodeRelayCaches(ctx, nodeID, arg); err != nil {
			controlLogger().WithError(err).WithField("node_id", nodeID).Warn("Could not store the node's relay caches")
			return
		}
		relayCacheReports.mu.Lock()
		relayCacheReports.stored[nodeID] = signature
		relayCacheReports.mu.Unlock()
	}
	if reconcileSupersededRelayCaches(ctx, nodeID, caches) {
		relayCacheReports.mu.Lock()
		relayCacheReports.checkedAt[nodeID] = now
		relayCacheReports.mu.Unlock()
	}
}

// relayCacheParams is the stored form of a node's relay caches and a
// signature of the caches that ignores how many bytes each holds.
func relayCacheParams(caches []*ipcpb.RelayCachedAsset) (foghorndb.InsertNodeRelayCachesParams, string) {
	var arg foghorndb.InsertNodeRelayCachesParams
	seen := map[string]bool{}
	keys := make([]string, 0, len(caches))
	for _, c := range caches {
		hash, kind := c.GetAssetHash(), c.GetAssetType()
		if hash == "" || kind == "" || len(hash) > 32 || len(kind) > 10 || seen[kind+"/"+hash] {
			continue
		}
		seen[kind+"/"+hash] = true
		arg.ArtifactHashes = append(arg.ArtifactHashes, hash)
		arg.AssetTypes = append(arg.AssetTypes, kind)
		arg.TotalSizes = append(arg.TotalSizes, int64(c.GetTotalSizeBytes())) //nolint:gosec // object sizes fit int64
		arg.CachedSizes = append(arg.CachedSizes, int64(c.GetCachedBytes()))  //nolint:gosec // file sizes fit int64
		keys = append(keys, fmt.Sprintf("%s/%s/%d", kind, hash, c.GetTotalSizeBytes()))
	}
	slices.Sort(keys)
	return arg, strings.Join(keys, ",")
}

// reconcileSupersededRelayCaches tells the node to drop each VOD block cache
// it reported whose object is not of the size of the artifact's current
// version. ok is false when the check could not run.
func reconcileSupersededRelayCaches(ctx context.Context, nodeID string, caches []*ipcpb.RelayCachedAsset) bool {
	store := replacedCopyDrops()
	if store == nil {
		return false
	}
	params := foghorndb.ListSupersededRelayCachesParams{NodeID: nodeID}
	for _, c := range caches {
		if c.GetAssetType() != "vod" || c.GetAssetHash() == "" || c.GetTotalSizeBytes() == 0 {
			continue
		}
		params.ArtifactHashes = append(params.ArtifactHashes, c.GetAssetHash())
		params.TotalSizes = append(params.TotalSizes, int64(c.GetTotalSizeBytes())) //nolint:gosec // object sizes fit int64
	}
	if len(params.ArtifactHashes) == 0 {
		return true
	}
	rows, err := store.ListSupersededRelayCaches(ctx, params)
	if err != nil {
		controlLogger().WithError(err).WithField("node_id", nodeID).Warn("Could not check the node's relay caches against current versions")
		return false
	}
	for _, row := range rows {
		size := uint64(row.CurrentSizeBytes) //nolint:gosec // stored sizes are positive
		fields := logging.Fields{"node_id": nodeID, "artifact_hash": row.ArtifactHash, "current_size_bytes": size}
		// A drop still open for this node keeps naming its stored object, so
		// a same-size whole copy of the previous version stays superseded.
		if err := tellReplacedCopyDrop(ctx, nodeID, row.ArtifactHash, uuid.NewString(), size, row.OpenObjectVersion); err != nil {
			controlLogger().WithError(err).WithFields(fields).Warn("Could not tell the node to drop a relay cache of a previous version")
			continue
		}
		controlLogger().WithFields(fields).Info("Told the node to drop a relay cache of a previous version")
	}
	return true
}

// relayCacheHolders lists the nodes whose last report names a relay block
// cache of the VOD.
func relayCacheHolders(ctx context.Context, hash string) ([]string, error) {
	store := replacedCopyDrops()
	if store == nil {
		return nil, nil
	}
	nodes, err := store.ListRelayCacheHolderNodes(ctx, hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return nodes, nil
}
