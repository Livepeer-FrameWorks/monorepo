package delivery

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/webhooksig"
)

type recordingStore struct {
	settled, deferred, skipped []string
	deferredPermanent          bool
}

func (r *recordingStore) Claim(context.Context, int) ([]ledger.Claim, error) { return nil, nil }
func (r *recordingStore) SigningKeys(context.Context, string, string) ([]webhooksig.Key, error) {
	return []webhooksig.Key{webhooksig.Key("0123456789abcdef0123456789abcdef")}, nil
}
func (r *recordingStore) Settle(_ context.Context, c ledger.Claim, _ ledger.Outcome, _ func() float64) (ledger.SettleResult, error) {
	r.settled = append(r.settled, c.TenantID)
	return ledger.SettleResult{Settled: true, Status: ledger.DeliverySucceeded}, nil
}
func (r *recordingStore) SettleInternal(_ context.Context, c ledger.Claim, _ string, permanent bool, _ func() float64) (ledger.SettleResult, error) {
	r.deferred = append(r.deferred, c.TenantID)
	r.deferredPermanent = permanent
	return ledger.SettleResult{Settled: true, Status: ledger.DeliveryPending}, nil
}
func (r *recordingStore) ClaimedURL(_ context.Context, c ledger.Claim) (string, bool, error) {
	return c.EndpointURL, true, nil
}
func (r *recordingStore) SkipSuspendedTenant(_ context.Context, c ledger.Claim) (int, error) {
	r.skipped = append(r.skipped, c.TenantID)
	return 3, nil
}
func (r *recordingStore) RecordTestDelivery(context.Context, string, string, string, ledger.Outcome) (ledger.Delivery, ledger.Attempt, error) {
	return ledger.Delivery{}, ledger.Attempt{}, nil
}

func TestWorkerSendsOnlyForTenantsInGoodStanding(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	opts := rootCAs(srv)
	opts.Policy = loopbackPolicy(t, srv)
	event := storedClipReady(t)

	process := func(t *testing.T, guard *tenantstate.Guard, tenant string) (*recordingStore, int32) {
		t.Helper()
		before := hits.Load()
		store := &recordingStore{}
		w := &Worker{Store: store, Tenants: guard, Sender: &Sender{HTTP: NewHTTPClient(opts)}}
		w.Process(ledger.Claim{DeliveryID: "d", TenantID: tenant, EndpointID: "e", EndpointURL: srv.URL, APIVersion: ledger.APIVersionV1, LeaseToken: "l", Event: event}, time.Now().Add(ledger.Lease))
		return store, hits.Load() - before
	}

	t.Run("active", func(t *testing.T) {
		store, sent := process(t, new(tenantstatetest.Reader).Suspend("other").Guard(), "a")
		if sent != 1 || len(store.settled) != 1 || len(store.skipped) != 0 {
			t.Fatalf("sent %d, store %+v; want one settled send", sent, store)
		}
	})
	t.Run("suspended", func(t *testing.T) {
		store, sent := process(t, new(tenantstatetest.Reader).Suspend("a").Guard(), "a")
		if sent != 0 || len(store.settled) != 0 {
			t.Fatalf("sent %d webhooks for a suspended tenant, want 0", sent)
		}
		if len(store.skipped) != 1 || len(store.deferred) != 0 {
			t.Fatalf("store = %+v, want the tenant's backlog skipped", store)
		}
	})
	t.Run("state never read", func(t *testing.T) {
		store, sent := process(t, new(tenantstatetest.Reader).Fail(errors.New("down")).Guard(), "a")
		if sent != 0 || len(store.deferred) != 1 || store.deferredPermanent || len(store.skipped) != 0 {
			t.Fatalf("sent %d, store %+v; want the delivery kept and retried later", sent, store)
		}
	})
}
