package federation

import (
	"context"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
)

// PeerManagerProgressDeadline is the longest a healthy PeerManager leader goes
// without recording an advertisement round, which it runs every
// streamAdPushInterval.
const PeerManagerProgressDeadline = time.Minute

// peerManagerElectedJobs reads the cell's PeerManager lease and its leader's
// progress record from the cell's Redis.
type peerManagerElectedJobs struct {
	cache *RemoteEdgeCache
}

// NewPeerManagerElectedJobs returns the elected-job source of the cell's
// PeerManager. Every Foghorn replica of the cell reads the same Redis, so
// each exports the cell's federation leader.
func NewPeerManagerElectedJobs(cache *RemoteEdgeCache) electedjob.Source {
	return &peerManagerElectedJobs{cache: cache}
}

// PeerManagerElectedJob names the cell's PeerManager in elected-job metrics.
// The cell is part of the name because each cell elects its own leader.
func PeerManagerElectedJob(clusterID string) string {
	return "peer_manager:" + clusterID
}

// Snapshot reports the lease holder with its last renewal, and the last
// recorded progress. Without a lease holder the job is reported under the
// last leader that progressed, with no heartbeat.
func (s *peerManagerElectedJobs) Snapshot(ctx context.Context) ([]electedjob.State, error) {
	rec, err := s.cache.ReadLeaderRecord(ctx, leaderRole)
	if err != nil {
		return nil, err
	}
	holder := rec.Holder
	if holder == "" {
		holder = rec.ProgressHolder
	}
	if holder == "" {
		return nil, nil
	}
	return []electedjob.State{{
		Job:       PeerManagerElectedJob(s.cache.clusterID),
		Holder:    holder,
		Heartbeat: rec.Renewed,
		Progress:  rec.Progress,
	}}, nil
}

// recordProgress records a finished advertisement round. A failed write only
// costs observation, so it is logged at debug level.
func (pm *PeerManager) recordProgress() {
	if pm.cache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := pm.cache.RecordLeaderProgress(ctx, leaderRole, pm.instanceID); err != nil {
		pm.logger.WithError(err).Debug("Failed to record PeerManager progress")
	}
}
