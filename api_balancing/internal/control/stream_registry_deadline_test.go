package control

import (
	"context"
	"errors"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

type unansweredRegistryCommodore struct{}

func (unansweredRegistryCommodore) ResolveStreamContext(ctx context.Context, _, _, _, _ string) (*commodorepb.ResolveStreamContextResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The shared lookup has a longer limit than some of its callers, and each
// caller waits only as long as its own request allows.
func TestRegistryResolveReturnsAtTheCallersDeadline(t *testing.T) {
	r := NewStreamRegistry(unansweredRegistryCommodore{}, "cluster", time.Nanosecond)
	resolve := func(playbackID string) (StreamEntry, time.Duration, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		started := time.Now()
		entry, err := r.ResolveSourceByPlaybackID(ctx, playbackID)
		return entry, time.Since(started), err
	}
	if _, took, err := resolve("unknown"); !errors.Is(err, context.DeadlineExceeded) || took > time.Second {
		t.Fatalf("unanswered lookup = %v after %s, want the caller's deadline", err, took)
	}
	r.UpsertLocalSource(StreamEntry{StreamID: "stream-id", TenantID: "tenant", PlaybackID: "known", InternalName: "internal", RuntimeName: "live+internal", RequiresAuthKnown: true})
	if entry, took, err := resolve("known"); err != nil || entry.StreamID != "stream-id" || took > time.Second {
		t.Fatalf("stale entry = %+v, %v after %s, want it at the caller's deadline", entry, err, took)
	}
}
