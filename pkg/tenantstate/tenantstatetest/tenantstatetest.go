// Package tenantstatetest provides a settable tenant state source for tests.
package tenantstatetest

import (
	"context"
	"sync"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"
)

// Reader answers ValidateTenant from memory. Every tenant is active until
// Suspend, and Fail makes every read return an error.
type Reader struct {
	mu        sync.Mutex
	suspended map[string]bool
	err       error
}

// Suspend marks tenants as suspended by an operator.
func (r *Reader) Suspend(tenantIDs ...string) *Reader {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.suspended == nil {
		r.suspended = map[string]bool{}
	}
	for _, id := range tenantIDs {
		r.suspended[id] = true
	}
	return r
}

// Fail makes every later read return err; nil restores reads.
func (r *Reader) Fail(err error) *Reader {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
	return r
}

// Guard returns a new Guard, with empty caches, over r.
func (r *Reader) Guard() *tenantstate.Guard { return tenantstate.New(r) }

// ValidateTenant implements tenantstate.Reader.
func (r *Reader) ValidateTenant(_ context.Context, tenantID, _ string) (*quartermasterpb.ValidateTenantResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	s := r.suspended[tenantID]
	return &quartermasterpb.ValidateTenantResponse{Valid: !s, IsActive: !s, TenantId: tenantID, OperatorSuspended: s}, nil
}
