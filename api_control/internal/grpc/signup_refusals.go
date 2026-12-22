package grpc

import (
	"context"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// maxSignupRefusalKeys bounds the networks one interval keeps apart.
	// Further ones are counted together under an empty network.
	maxSignupRefusalKeys       = 1000
	signupRefusalFlushInterval = time.Minute

	signupRefusedPaused     = "signup_paused"
	signupRefusedBlocked    = "signup_blocked"
	signupRefusedLimited    = "signup_limited"
	signupRefusedDisposable = "disposable_email"
)

type signupRefusalKey struct{ network, surface, reason string }

// signupRefusals counts refused sign-ups per coarse network, method and
// reason until they are sent, so a refusal writes nothing by itself.
type signupRefusals struct {
	mu      sync.Mutex
	pending map[signupRefusalKey]*ipcpb.APIAuthFailureAggregate
}

func (r *signupRefusals) add(method, reason, clientIP string, at time.Time) {
	r.merge(&ipcpb.APIAuthFailureAggregate{
		IpPrefix: middleware.IPAuditPrefix(clientIP), Surface: "signup/" + method, Reason: reason,
		Count: 1, FirstSeen: at.Unix(), LastSeen: at.Unix(),
	})
}

func (r *signupRefusals) merge(refusal *ipcpb.APIAuthFailureAggregate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := signupRefusalKey{refusal.GetIpPrefix(), refusal.GetSurface(), refusal.GetReason()}
	known := r.pending[key]
	if known == nil && len(r.pending) >= maxSignupRefusalKeys {
		key.network, refusal.IpPrefix = "", ""
		known = r.pending[key]
	}
	if known == nil {
		if r.pending == nil {
			r.pending = map[signupRefusalKey]*ipcpb.APIAuthFailureAggregate{}
		}
		r.pending[key] = refusal
		return
	}
	known.Count += refusal.GetCount()
	known.FirstSeen = min(known.GetFirstSeen(), refusal.GetFirstSeen())
	known.LastSeen = max(known.GetLastSeen(), refusal.GetLastSeen())
}

// flush sends what was counted as one platform-scoped batch, in the format
// Bridge uses for rejected API calls. A batch that fails is counted again.
func (r *signupRefusals) flush(send func(*ipcpb.ServiceEvent) error) error {
	r.mu.Lock()
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	now := time.Now()
	batch := &ipcpb.APIAuthFailureBatch{Timestamp: now.Unix(), SourceNode: commodoreEventSource}
	for _, refusal := range pending {
		batch.Aggregates = append(batch.Aggregates, refusal)
	}
	id, err := uuid.NewV7()
	if err == nil {
		err = send(&ipcpb.ServiceEvent{
			EventId: id.String(), EventType: serviceevents.APIAuthFailureBatch, Source: commodoreEventSource, Timestamp: timestamppb.New(now),
			Payload: &ipcpb.ServiceEvent_ApiAuthFailureBatch{ApiAuthFailureBatch: batch},
		})
	}
	if err != nil {
		for _, refusal := range batch.GetAggregates() {
			r.merge(refusal)
		}
	}
	return err
}

func (s *CommodoreServer) countSignupRefusal(ctx context.Context, method, reason string) {
	s.signupRefusals.add(method, reason, requestClientIP(ctx), time.Now())
}

// runSignupRefusalFlush sends the counts every signupRefusalFlushInterval and
// once more when ctx ends.
func (s *CommodoreServer) runSignupRefusalFlush(ctx context.Context) {
	if s.decklogClient == nil {
		return
	}
	ticker := time.NewTicker(signupRefusalFlushInterval)
	defer ticker.Stop()
	for {
		stopping := false
		select {
		case <-ctx.Done():
			stopping = true
		case <-ticker.C:
		}
		if err := s.signupRefusals.flush(s.decklogClient.SendServiceEvent); err != nil {
			s.logger.WithError(err).Warn("Refused sign-up counts were not sent; keeping them for the next flush")
		}
		if stopping {
			return
		}
	}
}
