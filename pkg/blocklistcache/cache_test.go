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
	reports [][]*commodorepb.BlocklistHit
}

func (f *fakeSource) ReportBlocklistHits(_ context.Context, hits []*commodorepb.BlocklistHit) error {
	if f.err != nil {
		return f.err
	}
	f.reports = append(f.reports, hits)
	return nil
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

// Refusals are counted in memory and reported as one batch per entry; a batch
// Commodore did not take is reported with the next one. The abuse evaluator's
// lookup refuses nobody and is not counted.
func TestCacheReportsRefusalsInBatches(t *testing.T) {
	source := &fakeSource{entries: []*commodorepb.EnforcedBlocklistEntry{
		{Id: "net", EntryType: "publisher_cidr", Value: "203.0.113.0/24"},
		{Id: "host", EntryType: "target_host", Value: "blocked.example"},
		{Id: "ref", EntryType: "referrer_host", Value: "embed.example"},
	}}
	cache := New(func() Source { return source }, logging.NewLogger())
	if err := cache.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		cache.BlockedPublisher("203.0.113.9")
	}
	cache.BlockedPublisher("198.51.100.1")
	cache.BlockedTarget("rtmp://blocked.example/live/key")
	cache.BlockedReferrer("https://embed.example", "")
	cache.RefusedHost("hooks.blocked.example")
	cache.BlockedHost("blocked.example")
	if len(source.reports) != 0 {
		t.Fatal("a refusal was reported by itself")
	}

	source.err = errors.New("unavailable")
	if err := cache.ReportHits(context.Background()); err == nil {
		t.Fatal("failed report returned no error")
	}
	source.err = nil
	cache.BlockedPublisher("203.0.113.10")
	if err := cache.ReportHits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(source.reports) != 1 {
		t.Fatalf("sent %d reports, want 1", len(source.reports))
	}
	counts := map[string]int64{}
	for _, hit := range source.reports[0] {
		counts[hit.GetEntryId()] = hit.GetCount()
		if hit.GetLastHitAt() == nil {
			t.Fatalf("hit without a time: %v", hit)
		}
	}
	if len(counts) != 3 || counts["net"] != 101 || counts["host"] != 2 || counts["ref"] != 1 {
		t.Fatalf("reported %v", counts)
	}
	if err := cache.ReportHits(context.Background()); err != nil || len(source.reports) != 1 {
		t.Fatalf("an idle interval was reported: %v, %d reports", err, len(source.reports))
	}
}
