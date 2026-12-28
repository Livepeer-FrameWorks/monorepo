package control

import (
	"context"
	"frameworks/api_balancing/internal/database/foghorndb"
	"slices"
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
)

// RelayCacheDeleteWindow is how long after an artifact's deletion its delete
// keeps being sent to nodes that have not yet received it, such as a node that
// was offline when the artifact was deleted.
const RelayCacheDeleteWindow = 24 * time.Hour

// fanOutHeartbeatWindow bounds a fan-out to nodes that heartbeated recently.
const fanOutHeartbeatWindow = 2 * time.Minute

var (
	fanOutNodeIDs = func() []string {
		return state.DefaultManager().HeartbeatingNodeIDs(fanOutHeartbeatWindow)
	}
	// fanOutArtifactHolders lists the nodes whose inventory names an artifact.
	fanOutArtifactHolders = func(hash string) []string {
		return state.DefaultManager().ArtifactHolderNodeIDs(hash)
	}
	// fanOutRelayCacheHolders lists the nodes whose last report names a relay
	// block cache of a VOD.
	fanOutRelayCacheHolders = relayCacheHolders
	fanOutSendVod           = SendVodDelete
	fanOutSendClip          = SendClipDelete
	fanOutNow               = time.Now
	fanOutDelivery          = &fanOutLedger{sent: map[string]*fanOutEntry{}}
)

// fanOutLedger records, per deletion of an artifact, the nodes this replica
// already delivered it to, so the repeated fan-out passes reach each node once.
// A restored artifact can be deleted again, and nodes that got the earlier
// delete may have fetched it in between, so the time of the deletion is part of
// the record.
type fanOutLedger struct {
	mu   sync.Mutex
	sent map[string]*fanOutEntry
}

type fanOutEntry struct {
	deletedAt time.Time
	first     time.Time
	nodes     map[string]struct{}
}

// ArtifactDeleteFanOutNodeIDs returns the nodes a fan-out addresses.
func ArtifactDeleteFanOutNodeIDs() []string {
	return fanOutNodeIDs()
}

// SendArtifactDelete sends one node the delete command for an artifact of any
// type. A node that holds nothing of it confirms as well.
func SendArtifactDelete(nodeID, artifactType, hash string) error {
	requestID := uuid.NewString()
	switch artifactType {
	case "clip":
		return SendClipDelete(nodeID, &ipcpb.ClipDeleteRequest{ClipHash: hash, RequestId: requestID})
	case "dvr":
		return SendDVRDelete(nodeID, &ipcpb.DVRDeleteRequest{DvrHash: hash, RequestId: requestID})
	default:
		return SendVodDelete(nodeID, &ipcpb.VodDeleteRequest{VodHash: hash, RequestId: requestID})
	}
}

// SendArtifactDeleteToClusterNodes sends the delete command for a clip or VOD
// to every heartbeating node that may hold tenantID's media (see
// TenantMediaHolders) except skip and the nodes that already got this deletion.
// deletedAt is the time the artifact was deleted, which tells the deletions of a
// restored artifact apart; a caller that just committed the deletion passes the
// zero time, and every node is sent it. The
// read-through relay caches an artifact on any edge that served or processed it
// (.blocks, .partial, .dtsh, upload/ inputs) without that edge reporting the
// artifact in its inventory, so the catalog's holder list does not name every
// node with bytes of it. The node delete is idempotent and finds nothing on a
// node without copies. artifactType "chapter" is a DVR chapter, stored as a
// VOD. Returns the per-node failures, including a node for which holders could
// not answer; a failed node is tried again by the next call for the same
// artifact.
func SendArtifactDeleteToClusterNodes(ctx context.Context, holders *TenantMediaHolders, artifactType, hash, tenantID string, deletedAt time.Time, skip []string) map[string]error {
	if hash == "" || (artifactType != "clip" && artifactType != "vod" && artifactType != "chapter") {
		return nil
	}
	skipped := make(map[string]struct{}, len(skip))
	for _, id := range skip {
		skipped[id] = struct{}{}
	}
	failures := map[string]error{}
	var targets []string
	for _, nodeID := range fanOutNodeIDs() {
		if _, ok := skipped[nodeID]; ok || nodeID == "" || fanOutDelivery.delivered(hash, nodeID, deletedAt) {
			continue
		}
		mayHold, err := holders.NodeMayHold(ctx, nodeID, tenantID)
		if err != nil {
			failures[nodeID] = err
			continue
		}
		if mayHold {
			targets = append(targets, nodeID)
		}
	}
	for nodeID, err := range sendArtifactDeletes(artifactType, hash, targets, func(nodeID string) { fanOutDelivery.record(hash, nodeID, deletedAt) }) {
		failures[nodeID] = err
	}
	return failures
}

// SendReplacedChapterToClusterNodes tells every node whose inventory names the
// chapter, every node whose last report names a relay block cache of it, and
// every heartbeating node that may hold tenantID's media (see
// TenantMediaHolders), except keep, the node that holds the new version, to
// drop what it holds of a chapter's previous version: a copy of another size
// than currentSize or, when objectVersion is set, of another stored object
// (a repair can keep the size), its index and the relay's block caches of
// the chapter.
// After the drop such a node fetches the chapter again and gets the new
// version. The request deletes nothing else: the chapter can be finalized on
// any of these nodes again. Each telling is recorded, the node answers it,
// and RetellReplacedCopyDrops sends it again until the node answers dropped
// or not held. A node that misses it also reports the previous version when
// it returns, and ReconcileSupersededChapterCopies has it dropped then. The
// per-hash delivery ledger is left alone: it serves the artifact's deletion,
// which may still follow. Returns the per-node failures.
func SendReplacedChapterToClusterNodes(ctx context.Context, hash, tenantID, keep string, currentSize uint64, objectVersion string) map[string]error {
	failures, _ := sendReplacedChapterToClusterNodes(ctx, hash, tenantID, keep, currentSize, objectVersion)
	return failures
}

// sendReplacedChapterToClusterNodes is SendReplacedChapterToClusterNodes, and
// reports whether every node that may need the drop has a ledger row for it.
// A node whose telling was recorded but not delivered is told again by the
// ledger; one that could not be judged (its access history unreadable) or
// that a failed relay-cache lookup left out has no row, and only another pass
// reaches it.
func sendReplacedChapterToClusterNodes(ctx context.Context, hash, tenantID, keep string, currentSize uint64, objectVersion string) (map[string]error, bool) {
	if hash == "" {
		return nil, true
	}
	complete := true
	// A node told of this version before (an earlier pass, a repeated
	// command) is left to the drop ledger, which retells it while its drop is
	// open: telling it again would drop the current media it fetched since,
	// and the streams reading it.
	alreadyTold := map[string]bool{}
	if store := replacedCopyDrops(); store != nil && currentSize > 0 {
		told, err := store.ListReplacedCopyDropNodesForVersion(ctx, foghorndb.ListReplacedCopyDropNodesForVersionParams{
			ArtifactHash: hash, CurrentSizeBytes: int64(currentSize), CurrentObjectVersion: objectVersion, //nolint:gosec // artifact sizes fit int64
		})
		if err != nil {
			controlLogger().WithError(err).WithField("artifact_hash", hash).
				Warn("Could not read which nodes were told of a replaced version; telling none this pass")
			return map[string]error{}, false
		}
		for _, nodeID := range told {
			alreadyTold[nodeID] = true
		}
	}
	requestID := uuid.NewString()
	holders := NewTenantMediaHolders()
	failures := map[string]error{}
	reported := map[string]bool{}
	for _, nodeID := range fanOutArtifactHolders(hash) {
		reported[nodeID] = true
	}
	cacheHolders, err := fanOutRelayCacheHolders(ctx, hash)
	if err != nil {
		complete = false
		controlLogger().WithError(err).WithField("artifact_hash", hash).
			Warn("Could not list the nodes that hold relay caches of a replaced chapter")
	}
	for _, nodeID := range cacheHolders {
		reported[nodeID] = true
	}
	targets := fanOutNodeIDs()
	for nodeID := range reported {
		if !slices.Contains(targets, nodeID) {
			targets = append(targets, nodeID)
		}
	}
	for _, nodeID := range targets {
		if nodeID == "" || nodeID == keep || alreadyTold[nodeID] {
			continue
		}
		// A node that reports a copy or a relay cache holds the tenant's media;
		// the access history finds the nodes that may hold one unreported.
		if !reported[nodeID] {
			mayHold, err := holders.NodeMayHold(ctx, nodeID, tenantID)
			if err != nil {
				failures[nodeID] = err
				complete = false
				continue
			}
			if !mayHold {
				continue
			}
		}
		if err := tellReplacedCopyDrop(ctx, nodeID, hash, requestID, currentSize, objectVersion); err != nil {
			failures[nodeID] = err
		}
	}
	return failures, complete
}

func sendArtifactDeletes(artifactType, hash string, targets []string, delivered func(nodeID string)) map[string]error {
	if len(targets) == 0 {
		return nil
	}
	requestID := uuid.NewString()
	failures := map[string]error{}
	for _, nodeID := range targets {
		var err error
		if artifactType == "clip" {
			err = fanOutSendClip(nodeID, &ipcpb.ClipDeleteRequest{ClipHash: hash, RequestId: requestID})
		} else {
			err = fanOutSendVod(nodeID, &ipcpb.VodDeleteRequest{VodHash: hash, RequestId: requestID})
		}
		if err != nil {
			failures[nodeID] = err
			continue
		}
		if delivered != nil {
			delivered(nodeID)
		}
	}
	return failures
}

func (l *fanOutLedger) delivered(hash, nodeID string, deletedAt time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.sent[hash]
	if e == nil || deletedAt.IsZero() || !e.deletedAt.Equal(deletedAt) {
		return false
	}
	_, ok := e.nodes[nodeID]
	return ok
}

// record notes a delivery and drops entries older than RelayCacheDeleteWindow,
// which the fan-out pass no longer lists.
func (l *fanOutLedger) record(hash, nodeID string, deletedAt time.Time) {
	if deletedAt.IsZero() {
		return
	}
	now := fanOutNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	for h, e := range l.sent {
		if now.Sub(e.first) > RelayCacheDeleteWindow {
			delete(l.sent, h)
		}
	}
	e := l.sent[hash]
	if e == nil || !e.deletedAt.Equal(deletedAt) {
		e = &fanOutEntry{deletedAt: deletedAt, first: now, nodes: map[string]struct{}{}}
		l.sent[hash] = e
	}
	e.nodes[nodeID] = struct{}{}
}
