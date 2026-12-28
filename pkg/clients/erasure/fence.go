package erasure

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	fenceRefresh = time.Minute
	fenceRetry   = 5 * time.Second
)

// ErasedTenantLister lists the erased accounts. Authority asks Commodore.
type ErasedTenantLister interface {
	ErasedTenants(ctx context.Context) ([]string, error)
}

// Fence knows the erased accounts, whose late events a consumer drops. It never
// holds up a consumer: it answers from the last list it read, however old that
// is, and knows no erased account before the first. What is stored because of an
// old list is deleted by Commodore's later recounts of the account.
type Fence struct {
	source ErasedTenantLister
	logger logging.Logger

	mu      sync.RWMutex
	tenants map[string]struct{}

	// failing and unsupported keep a condition that lasts to one log line.
	failing     bool
	unsupported bool
}

// NewFence returns a fence that knows no erased account until Run has read the
// list.
func NewFence(source ErasedTenantLister, logger logging.Logger) *Fence {
	return &Fence{source: source, logger: logger}
}

// Run reads the list every minute until ctx ends.
func (f *Fence) Run(ctx context.Context) {
	for {
		wait := f.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refresh reads the list once and returns when to read it again. A failure keeps
// the last list. A Commodore release that has no such list counts as one without
// erased accounts.
func (f *Fence) refresh(ctx context.Context) time.Duration {
	listed, err := f.source.ErasedTenants(ctx)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return fenceRetry
	case status.Code(err) == codes.Unimplemented:
		if !f.unsupported {
			f.unsupported = true
			f.logger.Info("Commodore's release does not list erased accounts; events are processed without that check")
		}
		return fenceRefresh
	default:
		if !f.failing {
			f.failing = true
			f.logger.WithError(err).Warn("Could not read the list of erased accounts; the last list stays in use")
		}
		return fenceRetry
	}
	f.failing, f.unsupported = false, false
	tenants := make(map[string]struct{}, len(listed))
	for _, tenant := range listed {
		tenants[strings.ToLower(tenant)] = struct{}{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants = tenants
	return fenceRefresh
}

// Erased reports whether the account is on the last list. A nil fence knows no
// erased account.
func (f *Fence) Erased(tenantID string) bool {
	if f == nil {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	_, erased := f.tenants[strings.ToLower(tenantID)]
	return erased
}
