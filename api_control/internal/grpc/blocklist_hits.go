package grpc

import (
	"context"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxBlocklistHitBatch bounds the entries one report or flush writes.
	maxBlocklistHitBatch = 1000
	// blocklistHitFlushInterval is how often Commodore stores the refusals it
	// counted itself.
	blocklistHitFlushInterval = time.Minute
	blocklistHitFlushTimeout  = 10 * time.Second
)

// ReportBlocklistHits adds the refusals another service counted. Service
// credentials only.
func (s *CommodoreServer) ReportBlocklistHits(ctx context.Context, req *commodorepb.ReportBlocklistHitsRequest) (*commodorepb.ReportBlocklistHitsResponse, error) {
	if len(req.GetHits()) == 0 || len(req.GetHits()) > maxBlocklistHitBatch {
		return nil, status.Errorf(codes.InvalidArgument, "hits must hold 1..%d entries", maxBlocklistHitBatch)
	}
	// Merging gives each entry one element, which the upsert requires.
	var merged blocklist.HitCounter
	for _, hit := range req.GetHits() {
		id, err := uuid.Parse(hit.GetEntryId())
		if err != nil || hit.GetCount() < 1 || hit.GetLastHitAt() == nil {
			return nil, status.Error(codes.InvalidArgument, "each hit needs an entry UUID, a positive count and a time")
		}
		merged.PutBack([]blocklist.Hit{{EntryID: id.String(), Count: hit.GetCount(), Last: hit.GetLastHitAt().AsTime()}})
	}
	if err := s.storeBlocklistHits(ctx, merged.Take(maxBlocklistHitBatch)); err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "report_blocklist_hits"), err,
			"Failed to store blocklist hits", status.Error(codes.Unavailable, "blocklist hits not stored"))
	}
	return &commodorepb.ReportBlocklistHitsResponse{}, nil
}

func (s *CommodoreServer) storeBlocklistHits(ctx context.Context, batch []blocklist.Hit) error {
	params := commodoredb.AddBlocklistHitsParams{
		EntryIds: make([]string, len(batch)), HitCounts: make([]int64, len(batch)), LastHitsMs: make([]int64, len(batch)),
	}
	now := time.Now()
	for i, hit := range batch {
		if hit.Last.After(now) {
			hit.Last = now
		}
		params.EntryIds[i], params.HitCounts[i], params.LastHitsMs[i] = hit.EntryID, hit.Count, hit.Last.UnixMilli()
	}
	return commodoredb.New(s.dbFor(ctx)).AddBlocklistHits(ctx, params)
}

// countBlocklistHit counts a refusal by an entry of the platform blocklist. A
// refusal by a named sign-up list has no entry ID and is not counted.
func (s *CommodoreServer) countBlocklistHit(entryID string) {
	if _, err := uuid.Parse(entryID); err == nil {
		s.blocklistHits.Add(entryID, time.Now())
	}
}

// flushBlocklistHits stores what was counted. A batch that fails is kept for
// the next flush.
func (s *CommodoreServer) flushBlocklistHits(ctx context.Context) error {
	for {
		batch := s.blocklistHits.Take(maxBlocklistHitBatch)
		if len(batch) == 0 {
			return nil
		}
		if err := s.storeBlocklistHits(ctx, batch); err != nil {
			s.blocklistHits.PutBack(batch)
			return err
		}
	}
}

// runBlocklistHitFlush flushes every blocklistHitFlushInterval and once more
// when ctx ends.
func (s *CommodoreServer) runBlocklistHitFlush(ctx context.Context) {
	ticker := time.NewTicker(blocklistHitFlushInterval)
	defer ticker.Stop()
	for {
		stopping := false
		select {
		case <-ctx.Done():
			stopping = true
		case <-ticker.C:
		}
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blocklistHitFlushTimeout)
		if err := s.flushBlocklistHits(flushCtx); err != nil {
			s.logger.WithError(err).Warn("Blocklist hit counts were not stored; keeping them for the next flush")
		}
		cancel()
		if stopping {
			return
		}
	}
}
