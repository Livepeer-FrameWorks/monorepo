// Package tenantstate tells a service whether a platform operator suspended a
// tenant. Quartermaster's ValidateTenant is the only source.
package tenantstate

import (
	"context"
	"errors"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// freshFor bounds how long a suspension takes to reach a guarded service
	// once Quartermaster has it.
	freshFor = 15 * time.Second
	// failureFor keeps an unreachable Quartermaster from receiving one read
	// per request.
	failureFor = time.Second
	// readTimeout bounds one read.
	readTimeout = 3 * time.Second
	// lastKnownFor is how long background work may act on the last answer
	// while Quartermaster cannot be read.
	lastKnownFor = 10 * time.Minute
	maxTenants   = 20000
)

// ErrUnknown reports a tenant whose state could not be read.
var ErrUnknown = errors.New("tenant state unavailable")

// Reader reads a tenant's state from Quartermaster.
type Reader interface {
	ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error)
}

// Guard answers from short-lived per-tenant caches. A nil Guard knows no
// tenant, so it refuses privileged operations.
type Guard struct {
	reader    Reader
	fresh     *cache.Cache
	lastKnown *cache.Cache
}

// New returns a Guard that reads through reader with the service's own
// identity.
func New(reader Reader) *Guard {
	return &Guard{
		reader:    reader,
		fresh:     cache.New(cache.Options{TTL: freshFor, NegativeTTL: failureFor, MaxEntries: maxTenants}, cache.MetricsHooks{}),
		lastKnown: cache.New(cache.Options{TTL: lastKnownFor, MaxEntries: maxTenants}, cache.MetricsHooks{}),
	}
}

// Suspended reports whether a platform operator suspended the tenant. It
// returns an error wrapping ErrUnknown when the state cannot be read.
func (g *Guard) Suspended(ctx context.Context, tenantID string) (bool, error) {
	if g == nil || g.reader == nil {
		return false, ErrUnknown
	}
	value, ok, err := g.fresh.Get(ctx, tenantID, g.load)
	if err != nil {
		return false, errors.Join(ErrUnknown, err)
	}
	suspended, isBool := value.(bool)
	if !ok || !isBool {
		return false, ErrUnknown
	}
	return suspended, nil
}

// load reads with a fresh context: the caller's identity must not decide an
// answer that other callers share.
func (g *Guard) load(_ context.Context, tenantID string) (interface{}, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()
	resp, err := g.reader.ValidateTenant(ctx, tenantID, "")
	if err != nil {
		return nil, false, err
	}
	if resp == nil {
		return nil, false, errors.New("empty tenant validation response")
	}
	suspended := resp.GetOperatorSuspended()
	g.lastKnown.SetDefault(tenantID, suspended)
	return suspended, true, nil
}

// SuspendedLastKnown is Suspended for background work: while the state cannot
// be read it answers with the last state read within lastKnownFor, so an
// outage does not stop work for tenants known to be in good standing.
func (g *Guard) SuspendedLastKnown(ctx context.Context, tenantID string) (bool, error) {
	suspended, err := g.Suspended(ctx, tenantID)
	if err == nil || g == nil || g.lastKnown == nil {
		return suspended, err
	}
	if value, ok := g.lastKnown.Peek(tenantID); ok {
		if known, isBool := value.(bool); isBool {
			return known, nil
		}
	}
	return false, err
}

// Require refuses a privileged operation of a suspended tenant with
// grpcutil.AccountSuspendedError, and with Unavailable when the state cannot
// be read.
func (g *Guard) Require(ctx context.Context, tenantID string) error {
	suspended, err := g.Suspended(ctx, tenantID)
	if err != nil {
		if ctx.Err() != nil {
			return status.FromContextError(ctx.Err()).Err()
		}
		return status.Error(codes.Unavailable, "account state is temporarily unavailable; try again")
	}
	if suspended {
		return grpcutil.AccountSuspendedError()
	}
	return nil
}
