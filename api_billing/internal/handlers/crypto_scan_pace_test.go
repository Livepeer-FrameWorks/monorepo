package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestNetworkScanBackoff(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	limited := func(retryAfter string) error {
		return newCryptoScannerError("usdc_logs", newRPCStatusError(429, http.Header{"Retry-After": {retryAfter}}, []byte("slow down")))
	}
	scan := &networkScan{}
	for attempt, seconds := range []int{20, 40, 80, 160, 300, 300} {
		want := time.Duration(seconds) * time.Second
		scan.begin()
		scan.end(limited(""), now)
		if got := scan.retryAt.Sub(now); got != want {
			t.Fatalf("wait %d = %s, want %s", attempt+1, got, want)
		}
	}
	scan.begin()
	scan.committed(1, 10, "", nil)
	scan.end(limited(""), now)
	if got := scan.retryAt.Sub(now); got != cryptoScanBackoffFirst {
		t.Errorf("wait after progress = %s, want it to start over", got)
	}
	scan = &networkScan{}
	scan.end(limited("90"), now)
	if got := scan.retryAt.Sub(now); got != 90*time.Second {
		t.Errorf("wait with Retry-After 90 = %s", got)
	}
	scan = &networkScan{}
	scan.end(limited("86400"), now)
	if got := scan.retryAt.Sub(now); got != cryptoScanBackoffMax {
		t.Errorf("wait with a day of Retry-After = %s, want the longest wait", got)
	}
	// A quorum read hides the endpoints' own errors in its text only.
	scan = &networkScan{}
	scan.end(newCryptoScannerError("deposit_quorum", fmt.Errorf("read: %w", &rpcQuorumError{failures: []error{errors.New("down"), limited("")}})), now)
	if got := scan.retryAt.Sub(now); got != cryptoScanBackoffFirst {
		t.Errorf("wait after a quorum lost to a rate limit = %s", got)
	}
	scan = &networkScan{}
	scan.end(newCryptoScannerError("block_batch", newRPCStatusError(503, nil, nil)), now)
	if !scan.retryAt.IsZero() {
		t.Errorf("a server failure made the network wait until %s", scan.retryAt)
	}
}

// A step the endpoint cannot serve gets smaller until one fits, and larger
// again once steps succeed.
func TestNetworkScanStepFollowsWhatTheEndpointAllows(t *testing.T) {
	scan := &networkScan{}
	for _, err := range []error{newRPCStatusError(429, nil, nil), context.DeadlineExceeded} {
		scan.begin()
		scan.attempted = 100
		before := scan.stepLimit()
		scan.end(newCryptoScannerError("block_batch", err), time.Now())
		if got := scan.stepLimit(); got != 50 || got >= before && before != 50 {
			t.Fatalf("step after %v = %d, want half of the 100 attempted", err, got)
		}
	}
	scan.begin()
	scan.end(newCryptoScannerError("native_state", newRPCStatusError(429, nil, nil)), time.Now())
	if !scan.skipState || scan.stepLimit() != 50 {
		t.Fatalf("after a refused state read: skipState=%t step=%d", scan.skipState, scan.stepLimit())
	}
	for next := int64(1); next < 10; next++ {
		scan.committed(next, next, "", nil)
	}
	if scan.skipState || scan.stepLimit() != cryptoScanStepBlocks {
		t.Fatalf("after nine steps: skipState=%t step=%d", scan.skipState, scan.stepLimit())
	}
}
