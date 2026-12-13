package outbox

import (
	"context"
	"errors"
	"sync"
	"time"
)

// LeaseRenewer is an OPTIONAL interface a token-fenced Store may also
// implement so its worker keeps the claims it is still working on. RenewLease
// extends the lease of the claim id by lease from now when leaseToken still
// owns it, and reports whether it does; a row another worker re-claimed, or
// one already settled, reports false.
//
// A renewed lease can be short: a worker that dies or is cut off stops
// renewing, and its unsettled rows become claimable once one lease has passed
// since its last renewal, while a live worker keeps rows whose batch takes
// many leases to send.
type LeaseRenewer interface {
	RenewLease(ctx context.Context, id, leaseToken string, lease time.Duration) (held bool, err error)
}

// errLeaseNotHeld cancels a dispatch whose claim the worker can no longer
// prove it holds.
var errLeaseNotHeld = errors.New("outbox lease no longer held")

// leaseKeeper renews the leases of one claimed batch until every claim is
// settled. Each claim's lease is known to hold until one lease after the start
// of the last renewal that confirmed it (the store sets the new lease from its
// own clock, which is no earlier). Past that, or once the store reports the
// claim lost, the claim's dispatch is cancelled and the worker starts it no
// more.
type leaseKeeper struct {
	renewer LeaseRenewer
	lease   time.Duration

	mu      sync.Mutex
	claims  map[string]*keptLease
	stopped chan struct{}
	done    chan struct{}
}

type keptLease struct {
	token      string
	validUntil time.Time
	lost       bool
	cancel     context.CancelCauseFunc
}

// leaseRenewInterval is how often a held lease is renewed. Three renewals
// fit in each lease, so one failed or slow renewal does not lose it.
func leaseRenewInterval(lease time.Duration) time.Duration { return lease / 3 }

// leaseCheckInterval is how often the keeper looks for leases past their
// known validity between renewals.
func leaseCheckInterval(lease time.Duration) time.Duration {
	return min(time.Second, max(lease/20, time.Millisecond))
}

// keepLeases starts renewing claims claimed at claimedAt, or returns nil when
// the store does not renew leases.
func keepLeases[P any](store Store[P], lease time.Duration, claims []Claim[P], claimedAt time.Time) *leaseKeeper {
	renewer, ok := store.(LeaseRenewer)
	if !ok || lease <= 0 || len(claims) == 0 {
		return nil
	}
	k := &leaseKeeper{
		renewer: renewer,
		lease:   lease,
		claims:  make(map[string]*keptLease, len(claims)),
		stopped: make(chan struct{}),
		done:    make(chan struct{}),
	}
	for _, c := range claims {
		if c.LeaseToken == "" {
			continue
		}
		k.claims[c.ID] = &keptLease{token: c.LeaseToken, validUntil: claimedAt.Add(lease)}
	}
	go k.run()
	return k
}

func (k *leaseKeeper) run() {
	defer close(k.done)
	renew := time.NewTicker(leaseRenewInterval(k.lease))
	defer renew.Stop()
	check := time.NewTicker(leaseCheckInterval(k.lease))
	defer check.Stop()
	for {
		select {
		case <-k.stopped:
			return
		case <-renew.C:
			k.renewAll()
		case <-check.C:
		}
		k.cancelExpired(time.Now())
	}
}

// renewAll renews every unsettled claim once, bounding the round by the
// renewal interval so a silent database cannot stall the next round.
func (k *leaseKeeper) renewAll() {
	k.mu.Lock()
	pending := make(map[string]string, len(k.claims))
	for id, c := range k.claims {
		if !c.lost {
			pending[id] = c.token
		}
	}
	k.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), leaseRenewInterval(k.lease))
	defer cancel()
	for id, token := range pending {
		attemptedAt := time.Now()
		held, err := k.renewer.RenewLease(ctx, id, token, k.lease)
		if err != nil {
			continue
		}
		k.mu.Lock()
		if c, ok := k.claims[id]; ok {
			if held {
				c.validUntil = attemptedAt.Add(k.lease)
			} else {
				c.lost = true
			}
		}
		k.mu.Unlock()
	}
}

// cancelExpired cancels the dispatch of every claim lost or past its known
// validity.
func (k *leaseKeeper) cancelExpired(now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, c := range k.claims {
		if c.cancel != nil && (c.lost || !now.Before(c.validUntil)) {
			c.cancel(errLeaseNotHeld)
		}
	}
}

// dispatchContext returns the context to dispatch claim id under. It reports
// false when the claim is no longer known to be held, so the worker must not
// start it.
func (k *leaseKeeper) dispatchContext(parent context.Context, id string) (context.Context, context.CancelFunc, bool) {
	if k == nil {
		return parent, func() {}, true
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	c, ok := k.claims[id]
	if !ok {
		return parent, func() {}, true
	}
	if c.lost || !time.Now().Before(c.validUntil) {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancelCause(parent)
	c.cancel = cancel
	return ctx, func() { cancel(context.Canceled) }, true
}

// settled stops renewing claim id.
func (k *leaseKeeper) settled(id string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.claims, id)
}

// stop ends renewal and waits for a renewal round in progress.
func (k *leaseKeeper) stop() {
	if k == nil {
		return
	}
	close(k.stopped)
	<-k.done
}
