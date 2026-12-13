// Package blocklistcache holds Foghorn's copy of the platform blocklist
// entries it enforces: publisher networks at ingest admission, destination
// hosts at push and pull dispatch, and viewer referrer hosts at playback
// admission. Commodore owns the list; Foghorn polls it so no publish or viewer
// waits on a cross-service call.
package blocklistcache

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// RefreshInterval bounds how long an added or removed entry takes to reach
// every Foghorn.
const RefreshInterval = 15 * time.Second

const refreshTimeout = 10 * time.Second

// Source lists the enforced entries.
type Source interface {
	ListEnforcedBlocklist(ctx context.Context, entryTypes []string) (*commodorepb.ListEnforcedBlocklistResponse, error)
}

var enforcedTypes = []string{string(blocklist.PublisherCIDR), string(blocklist.TargetHost), string(blocklist.ReferrerHost)}

// Cache is safe for concurrent use. Until its first successful refresh it
// matches nothing.
type Cache struct {
	source   func() Source
	logger   logging.Logger
	snapshot atomic.Pointer[blocklist.Snapshot]
	loadedAt atomic.Int64
}

// New returns a cache that reads through source, which may return nil while
// Commodore is not connected.
func New(source func() Source, logger logging.Logger) *Cache {
	return &Cache{source: source, logger: logger}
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
	resp, err := source.ListEnforcedBlocklist(ctx, enforcedTypes)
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

// BlockedPublisher returns the entry blocking a publisher address.
func (c *Cache) BlockedPublisher(address string) (string, bool) {
	if c == nil {
		return "", false
	}
	return c.snapshot.Load().MatchAddress(blocklist.PublisherCIDR, address)
}

// BlockedTarget returns the entry blocking the host of a push target or pull
// source URI.
func (c *Cache) BlockedTarget(rawURI string) (string, bool) {
	if c == nil {
		return "", false
	}
	return c.snapshot.Load().MatchHost(blocklist.TargetHost, blocklist.URIHost(rawURI))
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
			return id, true
		}
	}
	return "", false
}

type sourceError string

func (e sourceError) Error() string { return string(e) }

const errNoSource = sourceError("commodore is not connected")

// BlockedHost reports whether a host, such as an endpoint host the abuse
// evaluator reads, is a blocklisted target host or a subdomain of one.
func (c *Cache) BlockedHost(host string) bool {
	if c == nil {
		return false
	}
	_, blocked := c.snapshot.Load().MatchHost(blocklist.TargetHost, host)
	return blocked
}
