package erasure

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	fenceRefresh = time.Minute
	// fenceStale is shorter than the time that Commodore waits between listing an
	// account and its final recount, so a consumer that did not learn of the
	// account no longer stores anything when that recount starts.
	fenceStale = 8 * time.Minute
)

// ErrFenceUnknown means that Commodore has not said lately which accounts were
// erased.
var ErrFenceUnknown = errors.New("the list of erased accounts is not up to date; Commodore must answer")

// Fence knows the erased accounts, whose late events a consumer must not store.
type Fence struct {
	list   func(ctx context.Context) ([]string, error)
	logger logging.Logger
	now    func() time.Time

	mu      sync.RWMutex
	tenants map[string]struct{}
	read    time.Time
}

// NewFence returns a fence that refuses to answer until Run has read the list.
func NewFence(authority *Authority, logger logging.Logger) *Fence {
	return &Fence{list: authority.ErasedTenants, logger: logger, now: time.Now}
}

// Run reads the list every minute until ctx ends.
func (f *Fence) Run(ctx context.Context) {
	for {
		wait := fenceRefresh
		if err := f.refresh(ctx); err != nil && ctx.Err() == nil {
			f.logger.WithError(err).Warn("Could not read the list of erased accounts")
			wait = fenceRefresh / 12
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (f *Fence) refresh(ctx context.Context) error {
	asked := f.now()
	listed, err := f.list(ctx)
	if err != nil {
		return err
	}
	tenants := make(map[string]struct{}, len(listed))
	for _, tenant := range listed {
		tenants[strings.ToLower(tenant)] = struct{}{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants, f.read = tenants, asked
	return nil
}

// Erased reports whether the account was erased. It fails when the list is not
// up to date.
func (f *Fence) Erased(tenantID string) (bool, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.read.IsZero() || f.now().Sub(f.read) > fenceStale {
		return false, ErrFenceUnknown
	}
	_, erased := f.tenants[strings.ToLower(tenantID)]
	return erased, nil
}
