package jobs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	// freezeRefusalRepeat is how long a refusal of the same artifact for the same reason stays at Debug
	// after its warning. A refused artifact is tried again after its failed-retry backoff (at most about
	// 80 minutes), so a stuck artifact warns a few times a day rather than on every attempt.
	freezeRefusalRepeat = 6 * time.Hour
	// maxFreezeRefusalKeys bounds the artifacts whose last warning is remembered.
	maxFreezeRefusalKeys = 10000
)

// Reasons a freeze is not asked for at all; the others are the freeze contract's own
// (control.PrepareLocalFreezeAssignment).
const (
	freezeRefusalCopiesOutsideOrigin  = "copies_outside_origin_cluster"
	freezeRefusalChapterNotStored     = "chapter_segments_not_stored"
	freezeRefusalSidecarProtocolStale = "sidecar_protocol_unsupported"
)

type freezeRefusalSeen struct {
	reason string
	at     time.Time
}

// freezeRefusalLog warns about the first refusal of an artifact, and again when the reason changes or
// freezeRefusalRepeat has passed; other refusals of it go to Debug.
type freezeRefusalLog struct {
	mu   sync.Mutex
	seen map[string]freezeRefusalSeen
	now  func() time.Time
}

func (l *freezeRefusalLog) shouldWarn(hash, reason string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	if l.seen == nil {
		l.seen = make(map[string]freezeRefusalSeen)
	}
	if last, ok := l.seen[hash]; ok && last.reason == reason && now.Sub(last.at) < freezeRefusalRepeat {
		return false
	}
	if len(l.seen) >= maxFreezeRefusalKeys {
		for key, last := range l.seen {
			if now.Sub(last.at) >= freezeRefusalRepeat {
				delete(l.seen, key)
			}
		}
		if len(l.seen) >= maxFreezeRefusalKeys {
			l.seen = make(map[string]freezeRefusalSeen)
		}
	}
	l.seen[hash] = freezeRefusalSeen{reason: reason, at: now}
	return true
}

func (l *freezeRefusalLog) forget(hash string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.seen, hash)
}

// deferFreeze records a freeze that was not assigned on the artifact (DeferArtifactFreeze): sync_error
// carries the reason and the artifact moves to the failed-retry backoff, behind the artifacts not yet
// tried. It warns once per artifact and reason.
func (r *ArtifactReconciler) deferFreeze(ctx context.Context, hash, tenantID, reason, detail string, fields logging.Fields) {
	syncError := "freeze not assigned: " + reason
	if detail != "" {
		syncError += ": " + detail
	}
	entry := r.logger.WithFields(fields).WithFields(logging.Fields{"artifact_hash": hash, "tenant_id": tenantID, "reason": reason})
	if detail != "" {
		entry = entry.WithField("detail", detail)
	}
	if r.refusals.shouldWarn(hash, reason) {
		entry.Warn("Freeze not assigned; the artifact waits for the failed-freeze retry")
	} else {
		entry.Debug("Freeze not assigned; the artifact waits for the failed-freeze retry")
	}
	if r.db == nil {
		return
	}
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		_, err := foghorndb.New(r.db).DeferArtifactFreeze(ctx, foghorndb.DeferArtifactFreezeParams{SyncError: syncError, ArtifactHash: hash, TenantID: tenantID})
		return err
	})
	if err != nil {
		r.logger.WithError(err).WithField("artifact_hash", hash).Warn("Failed to record an unassigned freeze")
	}
}

// copiesOutsideOriginDetail names the origin and the nodes holding the copies.
func copiesOutsideOriginDetail(origin string, nodeIDs []string) string {
	return fmt.Sprintf("every complete copy is outside origin cluster %s (nodes %s)", origin, strings.Join(nodeIDs, ", "))
}
