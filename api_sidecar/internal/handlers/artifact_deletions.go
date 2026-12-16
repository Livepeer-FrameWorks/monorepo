package handlers

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"
)

var errArtifactDeletedOnNode = errors.New("artifact deleted on this node")

// Remember deletes long enough to reject work dispatched before the command
// that arrives after it, and distinguish deleted files from lost files.
const artifactDeletionWindow = 30 * time.Minute

// Deletes cancel in-flight freezes, chapter finalization and sidecar retries.
type artifactDeletions struct {
	mu        sync.Mutex
	deletedAt map[string]time.Time
	work      map[string]map[uint64]context.CancelCauseFunc
	nextID    uint64
}

var nodeArtifactDeletions = newArtifactDeletions()

func newArtifactDeletions() *artifactDeletions {
	return &artifactDeletions{
		deletedAt: make(map[string]time.Time),
		work:      make(map[string]map[uint64]context.CancelCauseFunc),
	}
}

// noteDeleted records a delete command for hash and cancels all work for that artifact.
func (d *artifactDeletions) noteDeleted(hash string) {
	if hash == "" {
		return
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for h, at := range d.deletedAt {
		if now.Sub(at) > artifactDeletionWindow {
			delete(d.deletedAt, h)
		}
	}
	d.deletedAt[hash] = now
	for _, cancel := range d.work[hash] {
		cancel(errArtifactDeletedOnNode)
	}
}

// deletedRecently reports whether a delete command for hash arrived within artifactDeletionWindow.
func (d *artifactDeletions) deletedRecently(hash string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.deletedAt[hash]
	return ok && time.Since(at) <= artifactDeletionWindow
}

// Register and check for a prior deletion in the same critical section.
func (d *artifactDeletions) trackWork(parent context.Context, hash string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	d.mu.Lock()
	if at, ok := d.deletedAt[hash]; ok && time.Since(at) <= artifactDeletionWindow {
		d.mu.Unlock()
		cancel(errArtifactDeletedOnNode)
		return ctx, func() {}
	}
	d.nextID++
	id := d.nextID
	if d.work[hash] == nil {
		d.work[hash] = make(map[uint64]context.CancelCauseFunc)
	}
	d.work[hash][id] = cancel
	d.mu.Unlock()
	return ctx, func() {
		d.mu.Lock()
		delete(d.work[hash], id)
		if len(d.work[hash]) == 0 {
			delete(d.work, hash)
		}
		d.mu.Unlock()
		cancel(nil)
	}
}

// Serialize the final rename with noteDeleted. Either the delete pass sees
// the new file or the tracked context is canceled before it can appear.
// Cross-device copying and fsync happen outside this lock.
func (d *artifactDeletions) publishFile(ctx context.Context, src, dst string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return os.Rename(src, dst)
}
