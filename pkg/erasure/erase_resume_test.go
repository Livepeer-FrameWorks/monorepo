//go:build schema_verify

package erasure

import (
	"slices"
	"testing"
	"time"
)

// A call that reaches its limit names the table it was at, and the next one
// continues there. Starting over each time would never reach the last table of a
// large account.
func TestEraseContinuesAtTheTableWhereItStopped_RealPG(t *testing.T) {
	conn, db := openMarket(t, "")
	limit := eraseTime
	t.Cleanup(func() { eraseTime = limit })
	eraseTime = -time.Second
	stopped := eraseOnce(t, conn, db, tenantA)
	if stopped.Counted || stopped.ResumeAt == "" || stopped.Deleted != 0 {
		t.Fatalf("result = %+v, want it to name the table it stopped at", stopped)
	}
	eraseTime = limit
	last := "market.a_orders"
	resumed, err := Erase(t.Context(), conn, db, Request{TenantID: tenantA, ResumeAt: last})
	if err != nil || !resumed.Done() || resumed.ResumeAt != "" {
		t.Fatalf("result = %+v, %v; a call that starts in the middle must still find what is before it", resumed, err)
	}
	if got := ids(t, conn, "market.d_keys"); !slices.Equal(got, []int{2}) {
		t.Errorf("keys = %v, want 2", got)
	}
}

// One search serves many batches. The rows are still checked when they change.
func TestEraseReadsManyKeysAtOnce_RealPG(t *testing.T) {
	conn, db := openMarket(t, "")
	page := erasePage
	t.Cleanup(func() { erasePage = page })
	erasePage = 700
	eraseUntilDone(t, conn, db, tenantA)
	if got := ids(t, conn, "market.a_orders"); !slices.Equal(got, []int{3}) {
		t.Errorf("orders = %v, want 3", got)
	}
}
