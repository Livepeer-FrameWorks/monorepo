package handlers

import (
	"math"
	"testing"
	"time"
)

func TestWalletRunwayUsesObservedDecreases(t *testing.T) {
	start := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	points := []walletBalancePoint{{at: start, eth: 1}, {at: start.Add(time.Hour), eth: .875},
		{at: start.Add(2 * time.Hour), eth: 1.5}, {at: start.Add(6 * time.Hour), eth: 1.125}}
	burn, days := estimateWalletRunway(points)
	if burn == nil || days == nil || math.Abs(*burn-2) > 1e-8 || math.Abs(*days-.5625) > 1e-8 {
		t.Fatalf("expected daily burn of 2 and runway of 0.5625, got %v %v", burn, days)
	}
	points = recordWalletBalancePoint(points, walletBalancePoint{at: start.Add(7 * time.Hour), eth: 1})
	if burn, days = estimateWalletRunway(points); burn != nil || days != nil {
		t.Fatal("an interrupted sampling window must be rebuilt before estimating runway")
	}
}
