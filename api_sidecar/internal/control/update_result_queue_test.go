package control

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func updateResultForQueue(requestID string) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{
		RequestId: requestID,
		Payload: &ipcpb.ControlMessage_UpdateApplyResult{UpdateApplyResult: &ipcpb.UpdateApplyResult{
			NodeId: "node-1", TargetRelease: "stable:v2",
		}},
	}
}

// A restart can leave the same row both pending and in flight. With the same
// content they are one message: one copy stays, and the preparation goes on.
func TestPendingCollisionWithEqualContentKeepsOne(t *testing.T) {
	resetControlState(t)
	dir := t.TempDir()
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", dir)
	pending := filepath.Join(dir, "same.pb")
	inflight := pending + ".sent.old"
	for _, path := range []string{pending, inflight} {
		if err := os.WriteFile(path, []byte("same content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareDurableOutboxForEpoch("new"); err != nil {
		t.Fatalf("prepare error = %v, want one copy kept", err)
	}
	if content, err := os.ReadFile(pending); err != nil || string(content) != "same content" {
		t.Errorf("pending row = %q, %v; want it kept", content, err)
	}
	if _, err := os.Stat(inflight); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the second copy is still there: %v", err)
	}
}

// A quarantined update result is the only trace of what an update did, so it
// stays until someone looks at it. Other quarantined rows go after their
// retention.
func TestQuarantinedUpdateResultIsNotSwept(t *testing.T) {
	dir := t.TempDir()
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", dir)
	old := time.Now().Add(-durableOutboxQuarantineRetention - time.Hour)
	var rows []string
	for _, msg := range []*ipcpb.ControlMessage{updateResultForQueue("attempt-1"), updateResultForQueue("")} {
		rows = append(rows, filepath.Join(dir, fmt.Sprintf("1-%s.pb.dead", safeOutboxID(durableOutboxMessageID(msg)))))
	}
	other := filepath.Join(dir, "2-dvr-x-completed.pb.dead")
	for _, path := range append(rows, other) {
		if err := os.WriteFile(path, []byte("unreadable"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := sweepDurableOutboxQuarantineLocked(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, path := range rows {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("quarantined update result %s was swept: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(other); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an expired quarantined row of another kind stayed: %v", err)
	}
}

// An update result that could not be stored waits in memory, where the queue
// drops its oldest messages when it is full. An update result is never one of
// them, and the next drain stores it once the disk works again.
func TestUpdateResultNeverUsesTheMemoryQueue(t *testing.T) {
	resetTestOutbox(t)
	broken := filepath.Join(t.TempDir(), "outbox-file")
	if err := os.WriteFile(broken, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", broken)
	result := updateResultForQueue("attempt-1")
	sendDesiredStateResult(result, false, nil, func(*ipcpb.ControlMessage) error { return fmt.Errorf("stream closed") })
	for i := range maxOutbox * 2 {
		enqueueOutbox(&ipcpb.ControlMessage{RequestId: fmt.Sprintf("sample-%d", i)})
	}
	outboxMu.Lock()
	kept := false
	for _, queued := range outbox {
		kept = kept || queued == result
	}
	outboxMu.Unlock()
	if !kept {
		t.Fatal("the update result was dropped from memory to make room")
	}

	dir := t.TempDir()
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", dir)
	stream := &fakeControlStream{}
	conn := &streamConn{stream: stream, epoch: "e1"}
	publishConn(conn)
	drainOutbox(conn)
	stored, err := filepath.Glob(filepath.Join(dir, "*update-apply*"))
	if err != nil || len(stored) != 1 {
		t.Errorf("stored update results = %v, %v; want the one from memory", stored, err)
	}
	outboxMu.Lock()
	defer outboxMu.Unlock()
	for _, queued := range outbox {
		if queued.GetUpdateApplyResult() != nil {
			t.Error("the update result stayed in memory after it was stored")
		}
	}
}
