package middleware

import (
	"context"
	"errors"
	"time"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	x402 "github.com/Livepeer-FrameWorks/monorepo/pkg/x402"
)

const (
	// The owner of a playback ID does not change, so an answer about it is
	// kept for minutes.
	viewerOwnerFresh = 5 * time.Minute
	viewerOwnerStale = 5 * time.Minute

	// No tenant-status event reaches the gateway, so an owner whose billing
	// status turned is noticed only by reading it again. An admission is used
	// for at most fresh+stale. Foghorn checks the owner on every resolve as
	// well, so this bounds when the gateway itself answers 402, not when
	// playback stops.
	viewerAdmittedFresh = 10 * time.Second
	viewerAdmittedStale = 5 * time.Second

	// A refusal is re-read sooner: the owner may have paid.
	viewerRefusedFresh = 5 * time.Second
	viewerRefusedStale = 5 * time.Second

	// viewerLookupRetry is how long unknown content and a failed lookup are
	// remembered.
	viewerLookupRetry = 3 * time.Second

	viewerLookupDeadline = 2 * time.Second

	// viewerColdWait is how long a viewer without a payment waits for an answer
	// nobody asked for yet. The lookup continues and serves the next viewer.
	viewerColdWait = 500 * time.Millisecond

	viewerOwnerEntries     = 20_000
	viewerAdmissionEntries = 10_000
	// viewerContentIDMax bounds the memory one entry can take. Playback IDs are
	// far shorter.
	viewerContentIDMax = 256
)

var (
	errViewerContentUnknown = errors.New("playback content has no known owner")
	errViewerOwnerUnknown   = errors.New("content owner's status is unknown")
)

// viewerAdmission is the content owner's billing status.
type viewerAdmission struct {
	billingModel      string
	isSuspended       bool
	isBalanceNegative bool
}

func (a viewerAdmission) paymentRequired() bool {
	return a.isSuspended || (a.billingModel == "prepaid" && a.isBalanceNegative)
}

// viewerPaymentCache answers who owns a playback ID and whether that owner's
// balance admits viewers, without a lookup per viewer. Concurrent viewers share
// one lookup per key, and a stale answer is served while it is refreshed.
type viewerPaymentCache struct {
	clients    *clients.ServiceClients
	owners     *cache.Cache
	admissions *cache.Cache
}

func newViewerPaymentCache(serviceClients *clients.ServiceClients) *viewerPaymentCache {
	return &viewerPaymentCache{
		clients: serviceClients,
		owners: cache.New(cache.Options{
			TTL: viewerOwnerFresh, StaleWhileRevalidate: viewerOwnerStale,
			NegativeTTL: viewerLookupRetry, MaxEntries: viewerOwnerEntries,
		}, cache.MetricsHooks{}),
		admissions: cache.New(cache.Options{
			NegativeTTL: viewerLookupRetry, MaxEntries: viewerAdmissionEntries,
			ValueLifetime: func(_ string, value interface{}) (time.Duration, time.Duration) {
				if admission, ok := value.(viewerAdmission); ok && admission.paymentRequired() {
					return viewerRefusedFresh, viewerRefusedStale
				}
				return viewerAdmittedFresh, viewerAdmittedStale
			},
		}, cache.MetricsHooks{}),
	}
}

// lookup returns the owner of resourcePath and the owner's billing status, or
// false when either is unknown or not answered before ctx ends.
func (v *viewerPaymentCache) lookup(ctx context.Context, resourcePath string) (*x402.ResourceResolution, viewerAdmission, bool) {
	owner, ok, err := v.owners.Get(ctx, resourcePath, v.loadOwner)
	if err != nil || !ok {
		return nil, viewerAdmission{}, false
	}
	resolution, ok := owner.(x402.ResourceResolution)
	if !ok {
		return nil, viewerAdmission{}, false
	}
	value, ok, err := v.admissions.Get(ctx, resolution.TenantID, v.loadAdmission)
	if err != nil || !ok {
		return nil, viewerAdmission{}, false
	}
	admission, ok := value.(viewerAdmission)
	return &resolution, admission, ok
}

// remember replaces the owner's billing status with one just read from Purser.
func (v *viewerPaymentCache) remember(tenantID string, admission viewerAdmission) {
	v.admissions.Delete(tenantID)
	v.admissions.SetDefault(tenantID, admission)
}

// loadOwner and loadAdmission read with a fresh context: one caller's identity
// or deadline must not decide an answer that other viewers share.
func (v *viewerPaymentCache) loadOwner(_ context.Context, resourcePath string) (interface{}, bool, error) {
	resolution, err := x402.ResolveResource(context.Background(), resourcePath, v.clients.Commodore)
	if err != nil || resolution == nil || resolution.TenantID == "" {
		return nil, false, errViewerContentUnknown
	}
	return *resolution, true, nil
}

func (v *viewerPaymentCache) loadAdmission(_ context.Context, tenantID string) (interface{}, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), viewerLookupDeadline)
	defer cancel()
	status, err := v.clients.Quartermaster.ValidateTenant(ctx, tenantID, "")
	if err != nil || status == nil || !status.Valid {
		return nil, false, errViewerOwnerUnknown
	}
	return viewerAdmission{
		billingModel:      status.BillingModel,
		isSuspended:       status.IsSuspended,
		isBalanceNegative: status.IsBalanceNegative,
	}, true, nil
}
