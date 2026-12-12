package bufferpids

import (
	"math"
	"testing"
	"time"
)

func TestForgetVanishedKeepsEdgesNewerThanInventory(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	inventoryStarted := time.Now()
	Remember("pull+gone", 10, inventoryStarted.Add(-time.Second))
	Remember("pull+new", 11, inventoryStarted.Add(time.Second))
	Remember("pull+kept", 12, inventoryStarted.Add(-time.Second))
	Remember("pull+bad", 0, inventoryStarted)
	ForgetVanished(map[string]struct{}{"pull+kept": {}}, inventoryStarted)
	if Current("pull+gone") != 0 || Current("pull+new") != 11 || Current("pull+kept") != 12 || Current("pull+bad") != 0 {
		t.Fatal("vanish pruning dropped a live buffer or kept a vanished one")
	}
}

func TestResolvePrefersExactMistBufferPID(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	Remember("pull+a", 20, time.Now())
	if got := Resolve("pull+a", map[string]any{"buffer_pid": float64(21)}, time.Now()); got != 21 || Current("pull+a") != 21 {
		t.Fatalf("Mist's buffer_pid was not preferred and recorded: got %d", got)
	}
	for _, invalid := range []any{nil, "21", float64(0), float64(-1), 1.5, math.NaN(), math.Inf(1), float64(1 << 53), []any{float64(21)}} {
		if got := Resolve("pull+a", map[string]any{"buffer_pid": invalid}, time.Now()); got != 21 {
			t.Fatalf("invalid buffer_pid %#v replaced the recorded pid: got %d", invalid, got)
		}
	}
	if got := Resolve("pull+none", nil, time.Now()); got != 0 {
		t.Fatalf("unknown runtime resolved to %d", got)
	}
}
