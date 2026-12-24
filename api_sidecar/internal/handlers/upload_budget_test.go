package handlers

import (
	"errors"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/netstat"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
)

const testUploadBudget = 250_000_000

type uploadBudgetRig struct {
	*uploadBudget
	reader *networkFixtureReader
	at     time.Time
	tx     uint64
	full   bool
}

func newUploadBudgetRig() *uploadBudgetRig {
	rig := &uploadBudgetRig{at: time.Unix(1000, 0), reader: &networkFixtureReader{}}
	rig.uploadBudget = newUploadBudget(storage.NewUploadPacer(1), rig.reader, func() bool { return rig.full })
	rig.budget = func() uint64 { return testUploadBudget }
	rig.second(0)
	return rig
}

// second advances one second in which other traffic sent bytes.
func (r *uploadBudgetRig) second(bytes uint64) uint64 {
	r.at, r.tx = r.at.Add(time.Second), r.tx+bytes
	r.reader.snapshot = netstat.Snapshot{At: r.at, Interfaces: []netstat.Counters{{Name: "eth0", Index: 1, Tx: r.tx}}}
	r.step()
	return r.rate
}

func (r *uploadBudgetRig) settle(bytes uint64) uint64 {
	for range 20 {
		r.second(bytes)
	}
	return r.rate
}

func TestUploadsUseOnlyWhatViewersLeave(t *testing.T) {
	rig := newUploadBudgetRig()
	if got := rig.settle(0); got != 175_000_000 {
		t.Fatalf("idle node gives uploads %d, want 70%% of the budget", got)
	}
	if got := rig.settle(100_000_000); got != 75_000_000 {
		t.Fatalf("with 100 MB/s of viewers uploads get %d, want 75 MB/s", got)
	}
	// The first sample with more viewers lowers the rate.
	if got := rig.second(170_000_000); got != 5_000_000 {
		t.Fatalf("uploads kept %d after viewers arrived", got)
	}
	if got := rig.settle(240_000_000); got != 5_000_000 {
		t.Fatalf("a node full of viewers gives uploads %d, want the 2%% minimum", got)
	}
}

func TestUploadsReturnGraduallyAfterViewersLeave(t *testing.T) {
	rig := newUploadBudgetRig()
	rig.settle(170_000_000)
	for i := range otherTrafficHold - 1 {
		if got := rig.second(0); got != 5_000_000 {
			t.Fatalf("sample %d after a burst raised uploads to %d", i+1, got)
		}
	}
	if got := rig.second(0); got != 30_000_000 {
		t.Fatalf("first raise = %d, want one 10%% step", got)
	}
}

func TestFullDiskRaisesTheUploadMinimum(t *testing.T) {
	rig := newUploadBudgetRig()
	rig.full = true
	if got := rig.settle(240_000_000); got != 25_000_000 {
		t.Fatalf("full disk gives uploads %d, want 10%% of the budget", got)
	}
	if headroom := 100 - capacity.MaxUtilization*100; uploadDiskPressurePercent > headroom {
		t.Fatalf("minimum of %d%% exceeds the %v%% viewer admission leaves free", uploadDiskPressurePercent, headroom)
	}
}

func TestUnreadableCountersKeepUploadsLow(t *testing.T) {
	rig := newUploadBudgetRig()
	rig.settle(0)
	rig.reader.err = errors.New("no counters")
	rig.step()
	if rig.rate != 25_000_000 {
		t.Fatalf("unmeasured rate = %d, want 10%% of the budget", rig.rate)
	}
}

func TestSmallBusyLineStillFinishesAPart(t *testing.T) {
	const partsInFlight, partBytes, requestLimitSeconds = 4, 64 << 20, 30 * 60
	for _, budget := range []uint64{1_250_000, 2_500_000, 6_250_000} { // 10, 20 and 50 Mbit/s
		rig := newUploadBudgetRig()
		rig.budget = func() uint64 { return budget }
		got := rig.settle(budget)
		if seconds := partsInFlight * partBytes / got; seconds >= requestLimitSeconds {
			t.Errorf("budget %d: %d bytes/s needs %d s per part, the request ends at %d s", budget, got, seconds, requestLimitSeconds)
		}
		if usable := uint64(float64(budget) * capacity.MaxUtilization); got > budget-usable {
			t.Errorf("budget %d: minimum %d exceeds the %d viewer admission leaves free", budget, got, budget-usable)
		}
	}
}
