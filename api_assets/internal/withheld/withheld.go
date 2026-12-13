// Package withheld holds Chandler's copy of the thumbnail asset keys that are
// not served to the public: those of operator-blocked streams and of
// suspended tenants. Commodore owns the decision; Chandler polls the list so
// no asset request waits on a cross-service call.
package withheld

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// RefreshInterval bounds how long a block or suspension takes to reach every
// Chandler.
const RefreshInterval = 15 * time.Second

const refreshTimeout = 10 * time.Second

// Source lists the withheld asset keys.
type Source interface {
	ListWithheldAssetKeys(ctx context.Context) (*commodorepb.ListWithheldAssetKeysResponse, error)
}

// Set is safe for concurrent use. Until its first successful refresh it
// withholds nothing.
type Set struct {
	source Source
	logger logging.Logger
	keys   atomic.Pointer[map[string]struct{}]
}

// New returns a set that reads through source.
func New(source Source, logger logging.Logger) *Set {
	return &Set{source: source, logger: logger}
}

// Store replaces the withheld keys.
func (s *Set) Store(keys []string) {
	next := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		next[key] = struct{}{}
	}
	s.keys.Store(&next)
}

// Withheld reports whether assetKey is withheld from the public.
func (s *Set) Withheld(assetKey string) bool {
	if s == nil {
		return false
	}
	keys := s.keys.Load()
	if keys == nil {
		return false
	}
	_, ok := (*keys)[assetKey]
	return ok
}

// Refresh replaces the set with Commodore's current list. On failure the
// previous list stays in force.
func (s *Set) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	resp, err := s.source.ListWithheldAssetKeys(ctx)
	if err != nil {
		return err
	}
	s.Store(resp.GetAssetKeys())
	return nil
}

// Run refreshes every RefreshInterval until ctx ends.
func (s *Set) Run(ctx context.Context) {
	failing := false
	refresh := func() {
		if err := s.Refresh(ctx); err != nil {
			if !failing {
				s.logger.WithError(err).Warn("Withheld asset list refresh failed; enforcing the last loaded list")
			}
			failing = true
			return
		}
		if failing {
			s.logger.Info("Withheld asset list refresh recovered")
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
