package mist

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestControllerIdentityFromResponse(t *testing.T) {
	id := ControllerIdentityFromResponse(map[string]any{"config": map[string]any{"iid": "AbCd", "version": "3.10 Generic_64", "time": float64(1)}})
	if id != (ControllerIdentity{InstanceID: "AbCd", Version: "3.10 Generic_64"}) || !id.Known() {
		t.Fatalf("identity = %+v", id)
	}
	if id := ControllerIdentityFromResponse(map[string]any{"active_streams": map[string]any{}}); id.Known() {
		t.Fatalf("a response without config gave identity %+v", id)
	}
}

// Refresh reads a known answer again in the background: the known answer stays
// until the read succeeds, a failed read leaves it, and reads stay shared and
// backed off.
func TestCapabilityCacheRefreshKeepsKnownAnswerUntilReadSucceeds(t *testing.T) {
	var probes atomic.Int32
	var answer atomic.Pointer[string]
	first := "frames"
	answer.Store(&first)
	release := make(chan struct{})
	var hold atomic.Bool
	cache, clock := newTestCapabilityCache(func(context.Context) (string, error) {
		probes.Add(1)
		if hold.Load() {
			<-release
		}
		if a := answer.Load(); a != nil {
			return *a, nil
		}
		return "", errors.New("mist down")
	})
	value := func() string {
		t.Helper()
		v, known, err := cache.Value(context.Background())
		if !known {
			t.Fatalf("answer unknown: %v", err)
		}
		return v
	}
	waitProbes := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for probes.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("probes = %d, want %d", probes.Load(), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			cache.mu.Lock()
			idle := cache.inflight == nil
			cache.mu.Unlock()
			if idle {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("probe still running")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if value() != "frames" {
		t.Fatal("first answer")
	}

	// A failed read keeps the known answer and starts the backoff.
	answer.Store(nil)
	cache.Refresh()
	waitProbes(2)
	waitIdle()
	if value() != "frames" {
		t.Fatal("a failed refresh dropped the known answer")
	}
	cache.Refresh()
	if probes.Load() != 2 {
		t.Fatalf("refresh during the backoff probed; probes = %d", probes.Load())
	}

	// After the backoff one shared read runs; the known answer serves meanwhile.
	clock.Advance(time.Second)
	second := "ms"
	answer.Store(&second)
	hold.Store(true)
	cache.Refresh()
	cache.Refresh()
	waitProbes(3)
	if value() != "frames" {
		t.Fatal("known answer not served while the refresh runs")
	}
	if probes.Load() != 3 {
		t.Fatalf("a running refresh was not shared; probes = %d", probes.Load())
	}
	close(release)
	waitIdle()
	if value() != "ms" {
		t.Fatal("a successful refresh did not replace the answer")
	}
}
