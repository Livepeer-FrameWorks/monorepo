package control

import (
	"context"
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
	fanOutSendVod  = SendVodDelete
	fanOutSendClip = SendClipDelete
	fanOutNow      = time.Now
	fanOutDelivery = &fanOutLedger{sent: map[string]*fanOutEntry{}}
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
// chapter, and every heartbeating node that may hold tenantID's media (see
// TenantMediaHolders), except keep, the node that holds
// the new version, to drop what it holds of a
// chapter's previous version: a copy of another size than currentSize, its
// index and the relay's block caches of the chapter. A relay cache that came
// from a peer carries no version identity, so it would keep serving the old
// bytes; after the drop such a node fetches the chapter again and gets the new
// version. The request deletes nothing else: the chapter can be finalized on
// any of these nodes again. A node that misses it reports the previous
// version when it returns, and ReconcileSupersededChapterCopies has it dropped
// then. The per-hash delivery ledger is left alone: it serves the artifact's
// deletion, which may still follow. Returns the per-node failures.
func SendReplacedChapterToClusterNodes(ctx context.Context, hash, tenantID, keep string, currentSize uint64) map[string]error {
	if hash == "" {
		return nil
	}
	requestID := uuid.NewString()
	holders := NewTenantMediaHolders()
	failures := map[string]error{}
	reported := map[string]bool{}
	for _, nodeID := range fanOutArtifactHolders(hash) {
		reported[nodeID] = true
	}
	targets := fanOutNodeIDs()
	for nodeID := range reported {
		if !slices.Contains(targets, nodeID) {
			targets = append(targets, nodeID)
		}
	}
	for _, nodeID := range targets {
		if nodeID == "" || nodeID == keep {
			continue
		}
		// A node that reports a copy holds the tenant's media; the access
		// history only finds the nodes that may hold a relay cache of it.
		if !reported[nodeID] {
			mayHold, err := holders.NodeMayHold(ctx, nodeID, tenantID)
			if err != nil {
				failures[nodeID] = err
				continue
			}
			if !mayHold {
				continue
			}
		}
		if err := fanOutSendVod(nodeID, &ipcpb.VodDeleteRequest{VodHash: hash, RequestId: requestID, CurrentSizeBytes: currentSize}); err != nil {
			failures[nodeID] = err
		}
	}
	return failures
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
