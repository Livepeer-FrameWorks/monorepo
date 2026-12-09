package state

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lib/pq"
)

func nodeDiagnosis(t *testing.T, w *inventoryWriter, nodeID string) NodeInventoryDiagnosis {
	t.Helper()
	for _, d := range w.diagnostics() {
		if d.NodeID == nodeID {
			return d
		}
	}
	t.Fatalf("no inventory diagnosis for %s in %+v", nodeID, w.diagnostics())
	return NodeInventoryDiagnosis{}
}

// The diagnosis of a node shows its last presence refresh, its last write and its result, failures counted by kind,
// commit-restart replays, and the copies the replica holds placed for it.
func TestInventoryDiagnosticsReportWritesFailuresAndPresence(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	// The write's result is recorded before the node's memo is stored, so wait for both.
	waitForDiagnosis(t, w, "node-1", func(d NodeInventoryDiagnosis) bool {
		return d.LastWriteResult == InventoryResultOK && !d.PresenceRefreshedAt.IsZero()
	})
	first := nodeDiagnosis(t, w, "node-1")
	if first.PresenceRefreshedAt.IsZero() || first.CopiesHeld != 2 || first.LastWriteKind != InventoryWriteFull || len(first.Failures) != 0 {
		t.Fatalf("after a full write: %+v, want presence set, 2 copies held, kind full, no failures", first)
	}

	repo.mu.Lock()
	repo.failWrites = 2
	repo.writeErr = fmt.Errorf("write inventory: %w", context.DeadlineExceeded)
	repo.mu.Unlock()
	w.submit("node-1", inventoryJobAt(2, "a", "b", "c"))
	waitForCalls(t, repo, "write", 2)
	waitForDiagnosis(t, w, "node-1", func(d NodeInventoryDiagnosis) bool { return d.Failures["timeout"] == 1 })

	repo.mu.Lock()
	repo.writeErr = &pq.Error{Code: "XX000", Message: "Commit of transaction that requires restart is not allowed"}
	repo.mu.Unlock()
	w.submit("node-1", inventoryJobAt(3, "a", "b", "c"))
	waitForCalls(t, repo, "write", 3)
	waitForDiagnosis(t, w, "node-1", func(d NodeInventoryDiagnosis) bool { return d.Failures["commit_restart"] == 1 })

	w.noteCommitReplay("node-1")
	w.noteCommitReplay("node-1")
	got := nodeDiagnosis(t, w, "node-1")
	if got.LastWriteResult != InventoryResultFailed || got.LastWriteKind != InventoryWriteDiff || got.LastWriteError == "" {
		t.Fatalf("last write = %s/%s %q, want a failed diff write with its error", got.LastWriteKind, got.LastWriteResult, got.LastWriteError)
	}
	if got.CommitRestartReplays != 2 || got.CopiesHeld != 2 || !got.PresenceRefreshedAt.Equal(first.PresenceRefreshedAt) {
		t.Fatalf("after two failed writes: %+v, want 2 replays, the 2 copies still held, presence unchanged", got)
	}

	w.forget("node-1")
	for _, d := range w.diagnostics() {
		if d.NodeID == "node-1" {
			t.Fatalf("a forgotten node is still diagnosed: %+v", d)
		}
	}
}

func TestInventoryFailureKinds(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timeout"},
		{context.Canceled, "canceled"},
		{&pq.Error{Code: "XX000", Message: "Commit of transaction that requires restart is not allowed"}, "commit_restart"},
		{&pq.Error{Code: "40001", Message: "could not serialize access"}, "serialization"},
		{&pq.Error{Code: "40P01", Message: "deadlock detected"}, "deadlock"},
		{&pq.Error{Code: "08006", Message: "connection failure"}, "connection"},
		{errors.New("boom"), "other"},
	} {
		if got := inventoryFailureKind(tc.err); got != tc.want {
			t.Errorf("inventoryFailureKind(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func waitForDiagnosis(t *testing.T, w *inventoryWriter, nodeID string, ok func(NodeInventoryDiagnosis) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, d := range w.diagnostics() {
			if d.NodeID == nodeID && ok(d) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("diagnosis of %s never matched: %+v", nodeID, w.diagnostics())
		}
		time.Sleep(2 * time.Millisecond)
	}
}
