package handlers

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
)

// pressureUploads holds the recordings that a reclaim pass could not evict because no durable copy exists. One
// goroutine uploads them one after another, so no reclaim pass, and no write that waits for one, waits for an upload.
type pressureUploads struct {
	mu      sync.Mutex
	pending []FreezeCandidate
	queued  map[string]bool // asset hashes in pending or being uploaded
	running bool
}

// queuePressureUpload hands an unsynced recording to the upload goroutine and reports whether it was new there.
func (sm *StorageManager) queuePressureUpload(candidate FreezeCandidate) bool {
	q := &sm.pressureUploads
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queued[candidate.AssetHash] {
		return false
	}
	if q.queued == nil {
		q.queued = make(map[string]bool)
	}
	q.queued[candidate.AssetHash] = true
	q.pending = append(q.pending, candidate)
	if !q.running {
		q.running = true
		go sm.runPressureUploads()
	}
	return true
}

// uploadUnderWay reports whether an upload of the asset is running or waits for its turn.
func (sm *StorageManager) uploadUnderWay(assetHash string) bool {
	sm.freezeTracker.mu.RLock()
	uploading := sm.freezeTracker.inFlight[assetHash]
	sm.freezeTracker.mu.RUnlock()
	if uploading {
		return true
	}
	sm.pressureUploads.mu.Lock()
	defer sm.pressureUploads.mu.Unlock()
	return sm.pressureUploads.queued[assetHash]
}

func (sm *StorageManager) runPressureUploads() {
	q := &sm.pressureUploads
	for {
		q.mu.Lock()
		stopped := false
		select {
		case <-sm.stopCh:
			stopped = true
		default:
		}
		if stopped || len(q.pending) == 0 {
			q.pending, q.queued, q.running = nil, nil, false
			q.mu.Unlock()
			return
		}
		candidate := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()

		sm.uploadForLaterEviction(candidate)

		q.mu.Lock()
		delete(q.queued, candidate.AssetHash)
		q.mu.Unlock()
	}
}

func (sm *StorageManager) uploadForLaterEviction(candidate FreezeCandidate) {
	if _, err := os.Stat(candidate.FilePath); errors.Is(err, fs.ErrNotExist) {
		return
	}
	log := sm.logger.WithField("asset_hash", candidate.AssetHash)
	err := sm.freezeAsset(context.Background(), candidate)
	switch {
	case err == nil:
		log.Debug("Uploaded a recording for a later eviction pass")
	case strings.Contains(err.Error(), "freeze not approved: asset_not_found"):
		log.Warn("Skipped the upload of a recording that is not cataloged")
	default:
		log.WithError(err).Error("Failed to freeze asset for later eviction")
	}
}
