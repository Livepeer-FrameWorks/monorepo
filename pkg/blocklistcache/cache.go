// Package blocklistcache holds a service's in-memory copy of the platform
// blocklist entries it enforces. Commodore owns the list; the service polls it
// so that no publish, viewer or webhook call waits on a cross-service call.
package blocklistcache

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// RefreshInterval bounds how long an added or removed entry takes to reach
// every enforcing replica.
const RefreshInterval = 15 * time.Second

const refreshTimeout = 10 * time.Second

const (
	// hitReportInterval is how often the refusals counted here go to Commodore.
	hitReportInterval = time.Minute
	// maxHitReport is the most entries Commodore takes in one report.
	maxHitReport = 1000
)

// Source lists the enforced entries and takes the refusals counted for them.
type Source interface {
	ReportBlocklistHits(ctx context.Context, hits []*commodorepb.BlocklistHit) error
	ListEnforcedBlocklist(ctx context.Context, entryTypes []string) (*commodorepb.ListEnforcedBlocklistResponse, error)
}

// Cache is safe for concurrent use. Until its first successful refresh it
// matches nothing.
type Cache struct {
	source   func() Source
	types    []string
	logger   logging.Logger
	snapshot atomic.Pointer[blocklist.Snapshot]
	loadedAt atomic.Int64
	hits     blocklist.HitCounter
}

// New returns a cache of the entries of the given types that reads through
// source, which may return nil while Commodore is not connected.
func New(source func() Source, logger logging.Logger, types ...blocklist.Type) *Cache {
	c := &Cache{source: source, logger: logger}
	for _, entryType := range types {
		c.types = append(c.types, string(entryType))
	}
	return c
}

// Refresh replaces the snapshot with Commodore's current list. On failure the
// previous snapshot stays in force.
func (c *Cache) Refresh(ctx context.Context) error {
	source := c.source()
	if source == nil {
		return errNoSource
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	resp, err := source.ListEnforcedBlocklist(ctx, c.types)
	if err != nil {
		return err
	}
	entries := make([]blocklist.Entry, 0, len(resp.GetEntries()))
	for _, entry := range resp.GetEntries() {
		entries = append(entries, blocklist.Entry{ID: entry.GetId(), Type: blocklist.Type(entry.GetEntryType()), Value: entry.GetValue()})
	}
	c.Store(blocklist.NewSnapshot(entries))
	return nil
}

// Store replaces the snapshot.
func (c *Cache) Store(snapshot *blocklist.Snapshot) {
	c.snapshot.Store(snapshot)
	c.loadedAt.Store(time.Now().Unix())
}

// ReportHits sends the refusals counted since the last report. A batch that
// fails is kept for the next one.
func (c *Cache) ReportHits(ctx context.Context) error {
	for {
		batch := c.hits.Take(maxHitReport)
		if len(batch) == 0 {
			return nil
		}
		if err := c.reportHits(ctx, batch); err != nil {
			c.hits.PutBack(batch)
			return err
		}
	}
}

func (c *Cache) reportHits(ctx context.Context, batch []blocklist.Hit) error {
	source := c.source()
	if source == nil {
		return errNoSource
	}
	hits := make([]*commodorepb.BlocklistHit, 0, len(batch))
	for _, hit := range batch {
		hits = append(hits, &commodorepb.BlocklistHit{EntryId: hit.EntryID, Count: hit.Count, LastHitAt: timestamppb.New(hit.Last)})
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	return source.ReportBlocklistHits(ctx, hits)
}

// refused counts a refusal by entryID and returns the match unchanged.
func (c *Cache) refused(entryID string, blocked bool) (string, bool) {
	if blocked {
		c.hits.Add(entryID, time.Now())
	}
	return entryID, blocked
}

// RunHitReports reports every hitReportInterval until ctx ends.
func (c *Cache) RunHitReports(ctx context.Context) {
	ticker := time.NewTicker(hitReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.ReportHits(ctx); err != nil && ctx.Err() == nil {
				c.logger.WithError(err).Warn("Blocklist hit counts were not reported; keeping them for the next report")
			}
		}
	}
}

// Run refreshes every RefreshInterval until ctx ends.
func (c *Cache) Run(ctx context.Context) {
	failing := false
	refresh := func() {
		if err := c.Refresh(ctx); err != nil {
			if !failing {
				c.logger.WithError(err).Warn("Platform blocklist refresh failed; enforcing the last loaded list")
			}
			failing = true
			return
		}
		if failing {
			c.logger.Info("Platform blocklist refresh recovered")
		}
		failing = false
	}
	refresh()
	ticker := time.NewTicker(RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

// BlockedPublisher returns the entry blocking a publisher address. Like
// BlockedTarget and BlockedReferrer it counts a match as a refusal.
func (c *Cache) BlockedPublisher(address string) (string, bool) {
	if c == nil {
		return "", false
	}
	return c.refused(c.snapshot.Load().MatchAddress(blocklist.PublisherCIDR, address))
}

// BlockedTarget returns the entry blocking the host of a push target or pull
// source URI.
func (c *Cache) BlockedTarget(rawURI string) (string, bool) {
	if c == nil {
		return "", false
	}
	return c.refused(c.snapshot.Load().MatchHost(blocklist.TargetHost, blocklist.URIHost(rawURI)))
}

// BlockedReferrer returns the entry blocking the host of a viewer's Referer
// or Origin header. Either header naming a blocked host refuses the viewer.
func (c *Cache) BlockedReferrer(origin, referer string) (string, bool) {
	if c == nil {
		return "", false
	}
	snapshot := c.snapshot.Load()
	for _, raw := range []string{referer, origin} {
		if id, ok := snapshot.MatchHost(blocklist.ReferrerHost, blocklist.URIHost(raw)); ok {
			return c.refused(id, true)
		}
	}
	return "", false
}

type sourceError string

func (e sourceError) Error() string { return string(e) }

const errNoSource = sourceError("commodore is not connected")

// RefusedHost reports whether a request to a host, such as a webhook receiver,
// is refused because it is a blocklisted target host or a subdomain of one. It
// counts a match as a refusal.
func (c *Cache) RefusedHost(host string) bool {
	_, blocked := c.BlockedTargetHost(host)
	return blocked
}

// BlockedTargetHost is BlockedTarget for a bare host name.
func (c *Cache) BlockedTargetHost(host string) (string, bool) {
	if c == nil {
		return "", false
	}
	return c.refused(c.snapshot.Load().MatchHost(blocklist.TargetHost, host))
}

// BlockedHost answers the same question for the abuse evaluator, which reads
// endpoint hosts and refuses nobody, so a match is not counted.
func (c *Cache) BlockedHost(host string) bool {
	if c == nil {
		return false
	}
	_, blocked := c.snapshot.Load().MatchHost(blocklist.TargetHost, host)
	return blocked
}
