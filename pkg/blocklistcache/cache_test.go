package blocklistcache

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

type fakeSource struct {
	entries []*commodorepb.EnforcedBlocklistEntry
	err     error
	types   []string
}

func (f *fakeSource) ListEnforcedBlocklist(_ context.Context, types []string) (*commodorepb.ListEnforcedBlocklistResponse, error) {
	f.types = types
	if f.err != nil {
		return nil, f.err
	}
	return &commodorepb.ListEnforcedBlocklistResponse{Entries: f.entries}, nil
}

func TestCacheRefreshKeepsLastListOnFailure(t *testing.T) {
	source := &fakeSource{entries: []*commodorepb.EnforcedBlocklistEntry{
		{Id: "net", EntryType: "publisher_cidr", Value: "203.0.113.0/24"},
		{Id: "host", EntryType: "target_host", Value: "pirate-cdn.example"},
	}}
	cache := New(func() Source { return source }, logging.NewLogger(), blocklist.PublisherCIDR, blocklist.TargetHost)
	if _, ok := cache.BlockedPublisher("203.0.113.9"); ok {
		t.Fatal("unloaded cache matched")
	}
	if err := cache.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(source.types) != 2 {
		t.Fatalf("requested types %v", source.types)
	}
	if id, ok := cache.BlockedPublisher("203.0.113.9"); !ok || id != "net" {
		t.Fatalf("publisher = %q %v", id, ok)
	}
	if id, ok := cache.BlockedTarget("rtmp://ingest.pirate-cdn.example/live/key"); !ok || id != "host" {
		t.Fatalf("target = %q %v", id, ok)
	}
	source.err = errors.New("unavailable")
	if err := cache.Refresh(context.Background()); err == nil {
		t.Fatal("failed refresh reported success")
	}
	if _, ok := cache.BlockedPublisher("203.0.113.9"); !ok {
		t.Fatal("failed refresh dropped the loaded list")
	}
	if err := New(func() Source { return nil }, logging.NewLogger()).Refresh(context.Background()); err == nil {
		t.Fatal("refresh without Commodore reported success")
	}
	var nilCache *Cache
	if _, ok := nilCache.BlockedTarget("rtmp://pirate-cdn.example/x"); ok {
		t.Fatal("nil cache matched")
	}
}
