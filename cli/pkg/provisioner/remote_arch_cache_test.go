package provisioner

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// Every role render asks for the host's architecture. One release renders
// hundreds of roles, so each host is probed once per process, also when the
// first renders for it run at the same time.
func TestRemoteArchIsProbedOncePerHost(t *testing.T) {
	cache := &remoteArchCache{}
	key := remoteArchKey{address: "192.0.2.10", user: "root"}
	var probes atomic.Int32
	probe := func() (string, string, error) {
		probes.Add(1)
		return "linux", "arm64", nil
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			osName, arch, err := cache.resolve(key, probe)
			if err != nil || osName != "linux" || arch != "arm64" {
				t.Errorf("resolve = %q %q %v, want linux arm64", osName, arch, err)
			}
		})
	}
	wg.Wait()
	if got := probes.Load(); got != 1 {
		t.Fatalf("host probed %d times for 8 renders, want 1", got)
	}

	other := remoteArchKey{address: "192.0.2.11", user: "root"}
	if _, arch, err := cache.resolve(other, func() (string, string, error) { return "linux", "amd64", nil }); err != nil || arch != "amd64" {
		t.Fatalf("a second host must get its own probe: arch=%q err=%v", arch, err)
	}
}

// A probe that failed (host unreachable) must be retried by the next render,
// never answered from the cache.
func TestRemoteArchDoesNotRememberAFailedProbe(t *testing.T) {
	cache := &remoteArchCache{}
	key := remoteArchKey{address: "192.0.2.10", user: "root"}
	unreachable := errors.New("connection timed out")
	if _, _, err := cache.resolve(key, func() (string, string, error) { return "", "", unreachable }); !errors.Is(err, unreachable) {
		t.Fatalf("resolve error = %v, want the probe error", err)
	}
	osName, arch, err := cache.resolve(key, func() (string, string, error) { return "linux", "amd64", nil })
	if err != nil || osName != "linux" || arch != "amd64" {
		t.Fatalf("after a failed probe resolve = %q %q %v, want a fresh probe's linux amd64", osName, arch, err)
	}
}
