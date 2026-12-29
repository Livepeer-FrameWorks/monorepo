package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"time"
)

// ReplacedVersionPeerNotifier tells every peer cell that this cell replaced an
// artifact's media under the same hash, so each peer has its own nodes drop
// the previous version. It records a notice per peer before it sends, so a
// peer it cannot reach is told again by RetellReplacedVersionPeers. It reports
// whether the notices were recorded; false while the cell's peer set is not
// known yet.
type ReplacedVersionPeerNotifier func(ctx context.Context, tenantID, hash string, size uint64, objectVersion string) bool

// ReplacedVersionPeerRetell sends the pending notices again; it returns how
// many were sent.
type ReplacedVersionPeerRetell func(ctx context.Context) int

var (
	replacedVersionPeerNotifier atomic.Pointer[ReplacedVersionPeerNotifier]
	replacedVersionPeerRetell   atomic.Pointer[ReplacedVersionPeerRetell]
)

// replacedVersionPeerTimeout bounds one telling of every peer cell.
const replacedVersionPeerTimeout = 30 * time.Second

// SetReplacedVersionPeerNotifier registers the peer cells' notifier and the
// retell of its pending notices, which runs with the node drop retells.
func SetReplacedVersionPeerNotifier(fn ReplacedVersionPeerNotifier, retell ReplacedVersionPeerRetell) {
	if fn == nil {
		replacedVersionPeerNotifier.Store(nil)
	} else {
		replacedVersionPeerNotifier.Store(&fn)
	}
	if retell == nil {
		replacedVersionPeerRetell.Store(nil)
	} else {
		replacedVersionPeerRetell.Store(&retell)
	}
}

// TellPeersOfReplacedVersion tells the peer cells, in the background, that
// this cell replaced the artifact's media with the given version. It is the
// immediate telling of a replace whose durable fan-out follows
// (replaced_version_fanouts); its result is not waited for. A peer's
// edges relay the media from this cell's storage, and a running stream input
// there keeps the version it loaded: only the peer cell knows those nodes.
// The replace is committed before this runs, so a peer that cannot be reached
// delays nothing; its notice stays pending and is sent again.
func TellPeersOfReplacedVersion(tenantID, hash string, size uint64, objectVersion string) {
	fn := replacedVersionPeerNotifier.Load()
	if fn == nil || tenantID == "" || hash == "" || size == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), replacedVersionPeerTimeout)
		defer cancel()
		_ = (*fn)(ctx, tenantID, hash, size, objectVersion)
	}()
}

// retellReplacedVersionPeers sends the pending peer notices again.
func retellReplacedVersionPeers(ctx context.Context) {
	if fn := replacedVersionPeerRetell.Load(); fn != nil {
		(*fn)(ctx)
	}
}

// ObjectVersion is the opaque token nodes and peer cells compare to tell
// versions of an artifact's media apart: every publish (an operator repair, a
// chapter finalized again) writes a new attempt-addressed object, so the
// token changes even when the size does not. The object key names the tenant,
// which nodes are not told, so only a digest of it leaves Foghorn. "" for an
// artifact whose stored object is not known.
func ObjectVersion(objectKey string) string {
	objectKey = strings.TrimSpace(objectKey)
	if objectKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(objectKey))
	return hex.EncodeToString(sum[:16])
}
