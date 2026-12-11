package grpc

import (
	"context"
	"errors"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// tenantAdmissionFreshFor is how long one Purser admission answer serves
	// every ValidateTenant for that tenant, and so the longest a suspension or
	// other billing change takes to reach Bridge's admission.
	tenantAdmissionFreshFor = 5 * time.Second
	// tenantAdmissionLastGoodFor is how long a successful answer may stand in
	// for Purser while Purser is failing transiently.
	tenantAdmissionLastGoodFor = 5 * time.Minute
	// tenantAdmissionMaxTenants bounds each cache; eviction only costs a
	// Purser call.
	tenantAdmissionMaxTenants = 10000
	// tenantAdmissionMaxReserve caps the time kept back from the caller's
	// deadline to answer from the last good status.
	tenantAdmissionMaxReserve = 500 * time.Millisecond
)

type tenantAdmissionFetch func(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error)

// tenantAdmissionCache shares Purser admission answers between ValidateTenant
// calls: concurrent callers for one tenant wait on a single Purser call, an
// answer is reused for freshFor, and a transient Purser failure is answered
// with the tenant's last successful status instead of none.
type tenantAdmissionCache struct {
	fetch       tenantAdmissionFetch
	fresh       *cache.Cache
	lastGood    *cache.Cache
	lastGoodFor time.Duration
}

func newTenantAdmissionCache(fetch tenantAdmissionFetch, freshFor, lastGoodFor time.Duration) *tenantAdmissionCache {
	return &tenantAdmissionCache{
		fetch:       fetch,
		fresh:       cache.New(cache.Options{TTL: freshFor, MaxEntries: tenantAdmissionMaxTenants}, cache.MetricsHooks{}),
		lastGood:    cache.New(cache.Options{TTL: lastGoodFor, MaxEntries: tenantAdmissionMaxTenants}, cache.MetricsHooks{}),
		lastGoodFor: lastGoodFor,
	}
}

func (c *tenantAdmissionCache) status(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	if ctxkeys.GetAuthType(ctx) == "service" && grpcutil.FreshBillingAdmissionRequested(ctx) {
		// Delete also fences an older in-flight loader from republishing its answer.
		c.fresh.Delete(tenantID)
	}
	// Purser is waited on only until shortly before the caller's deadline, so
	// that a hanging Purser still leaves time to answer from the last good
	// status. The Purser call itself continues and refreshes the cache.
	waitCtx, cancel := admissionWaitContext(ctx)
	defer cancel()
	value, ok, err := c.fresh.Get(waitCtx, tenantID, func(loadCtx context.Context, key string) (interface{}, bool, error) {
		resp, fetchErr := c.fetch(loadCtx, key)
		if fetchErr != nil {
			return nil, false, fetchErr
		}
		c.lastGood.Set(key, resp, c.lastGoodFor)
		return resp, true, nil
	})
	if ok {
		if resp, typed := value.(*purserpb.GetTenantAdmissionStatusResponse); typed {
			return resp, nil
		}
	}
	if err == nil {
		return nil, status.Error(codes.Internal, "tenant admission status missing from cache")
	}
	if !transientPurserError(err) {
		// Purser answered about this tenant; an older answer must not outlive it.
		c.lastGood.Delete(tenantID)
		return nil, err
	}
	if previous, found := c.lastGood.Peek(tenantID); found {
		if resp, typed := previous.(*purserpb.GetTenantAdmissionStatusResponse); typed && c.withinLastGood(resp, time.Now()) {
			return resp, nil
		}
	}
	return nil, err
}

// admissionWaitContext ends a quarter of the caller's remaining time, at most
// tenantAdmissionMaxReserve, before the caller's deadline.
func admissionWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	remaining := time.Until(deadline)
	return context.WithTimeout(ctx, remaining-min(remaining/4, tenantAdmissionMaxReserve))
}

// withinLastGood ages an answer from Purser's database read, not from when this
// cache received it: an answer Purser itself served as last-good arrives
// already old, and the ages of the two caches must not add up.
func (c *tenantAdmissionCache) withinLastGood(resp *purserpb.GetTenantAdmissionStatusResponse, now time.Time) bool {
	if resp.GetReadAt() == nil {
		return true
	}
	return now.Sub(resp.GetReadAt().AsTime()) <= c.lastGoodFor
}

// transientPurserError reports whether err says Purser could not answer, as
// opposed to an answer about the tenant or the request.
func transientPurserError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted,
		codes.Internal, codes.Unknown, codes.Canceled:
		return true
	default:
		return false
	}
}
