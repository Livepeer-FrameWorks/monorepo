package middleware

import (
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A billing answer Purser read long ago, relayed through Quartermaster's
// caches, may stand in for an unreachable Quartermaster only until
// lastGoodMaxAge after that read, not after the gateway's own fetch.
func TestTenantCacheAgesLastKnownFromPurserRead(t *testing.T) {
	timing := shortTenantCacheTiming()
	timing.ttlJitter = 0
	timing.staleWindow = 0
	timing.lastGoodMaxAge = 200 * time.Millisecond
	answer := activeTenantResponse()
	answer.BillingReadAt = timestamppb.New(time.Now().Add(-timing.lastGoodMaxAge + 50*time.Millisecond))
	v := &countingTenantValidator{}
	v.set(answer, nil)
	tc := newTenantCache(v, logging.NewLogger(), timing)
	if _, err := tc.GetBillingAccessStatus("t1"); err != nil {
		t.Fatalf("first lookup: %v", err)
	}
	v.set(nil, errors.New("quartermaster unavailable"))
	time.Sleep(80 * time.Millisecond)
	if _, err := tc.GetBillingAccessStatus("t1"); err == nil {
		t.Fatal("an answer Purser read past lastGoodMaxAge ago admitted rated work during an outage")
	}
}

// A read time ahead of the gateway's clock is clamped, so skew cannot extend
// the last-known window.
func TestBillingReadTimeClampsFutureReads(t *testing.T) {
	now := time.Now()
	answer := activeTenantResponse()
	answer.BillingReadAt = timestamppb.New(now.Add(time.Hour))
	if got := billingReadTime(answer, now); !got.Equal(now) {
		t.Fatalf("billingReadTime = %v, want clamped to %v", got, now)
	}
	answer.BillingReadAt = nil
	if got := billingReadTime(answer, now); !got.Equal(now) {
		t.Fatalf("billingReadTime without a read time = %v, want %v", got, now)
	}
}
