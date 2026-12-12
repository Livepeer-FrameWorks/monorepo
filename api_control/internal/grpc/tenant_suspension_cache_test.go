package grpc

import (
	"context"
	"errors"
	"testing"
	"time"
)

type suspensionReads struct {
	answers []bool
	errs    []error
	calls   int
	during  func()
}

func (r *suspensionReads) read(context.Context, string) (bool, error) {
	i := r.calls
	r.calls++
	if r.during != nil {
		r.during()
	}
	if i < len(r.errs) && r.errs[i] != nil {
		return false, r.errs[i]
	}
	return r.answers[i], nil
}

func TestTenantSuspensionCacheExpiresAfterTTL(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := tenantSuspensionCache{now: func() time.Time { return now }}
	reads := &suspensionReads{answers: []bool{false, true}}
	for _, step := range []struct {
		advance time.Duration
		want    bool
		calls   int
	}{
		{0, false, 1},
		{tenantSuspensionCacheTTL - time.Nanosecond, false, 1},
		{time.Nanosecond, true, 2},
	} {
		now = now.Add(step.advance)
		got, err := cache.tenantSuspended(context.Background(), "tenant", reads.read)
		if err != nil || got != step.want || reads.calls != step.calls {
			t.Fatalf("after %v: suspended=%v err=%v reads=%d, want %v with %d reads", step.advance, got, err, reads.calls, step.want, step.calls)
		}
	}
}

// A failed read is returned, never cached, and never answered from an expired
// entry: the caller refuses and the next call reads again.
func TestTenantSuspensionCacheFailsClosed(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := tenantSuspensionCache{now: func() time.Time { return now }}
	reads := &suspensionReads{answers: []bool{false, false, true}, errs: []error{nil, errors.New("db down"), nil}}
	if _, err := cache.tenantSuspended(context.Background(), "tenant", reads.read); err != nil {
		t.Fatal(err)
	}
	now = now.Add(tenantSuspensionCacheTTL)
	if _, err := cache.tenantSuspended(context.Background(), "tenant", reads.read); err == nil {
		t.Fatal("a failed read after expiry was answered from the cache")
	}
	if got, err := cache.tenantSuspended(context.Background(), "tenant", reads.read); err != nil || !got || reads.calls != 3 {
		t.Fatalf("suspended=%v err=%v reads=%d, want a fresh read answering suspended", got, err, reads.calls)
	}
}

// A read that was in flight when the tenant was invalidated may hold the state
// from before the change, so its answer is not stored.
func TestTenantSuspensionCacheDropsAReadOverlappingAnInvalidation(t *testing.T) {
	var cache tenantSuspensionCache
	reads := &suspensionReads{answers: []bool{false, true}}
	reads.during = func() {
		if reads.calls == 1 {
			cache.invalidate("tenant")
		}
	}
	if got, err := cache.tenantSuspended(context.Background(), "tenant", reads.read); err != nil || got {
		t.Fatalf("first read = %v, %v", got, err)
	}
	if got, err := cache.tenantSuspended(context.Background(), "tenant", reads.read); err != nil || !got || reads.calls != 2 {
		t.Fatalf("second read suspended=%v err=%v reads=%d, want a fresh read answering suspended", got, err, reads.calls)
	}
}

func TestTenantSuspensionCacheKeepsTenantsApart(t *testing.T) {
	var cache tenantSuspensionCache
	cache.store("suspended", true, cache.currentGeneration())
	reads := &suspensionReads{answers: []bool{false}}
	if got, err := cache.tenantSuspended(context.Background(), "other", reads.read); err != nil || got || reads.calls != 1 {
		t.Fatalf("other tenant suspended=%v err=%v reads=%d", got, err, reads.calls)
	}
	if got, _ := cache.tenantSuspended(context.Background(), "suspended", reads.read); !got {
		t.Fatal("suspended tenant answered as not suspended")
	}
}
