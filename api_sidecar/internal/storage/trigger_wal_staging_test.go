package storage

import (
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// blockFirstStagingSync makes the first staging directory sync wait until release is closed, and
// closes entered once it is waiting.
func blockFirstStagingSync(w *TriggerWAL) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.syncStagingDir = func(dir string) error {
		first := false
		once.Do(func() { first = true })
		if first {
			close(entered)
			<-release
		}
		return syncDir(dir)
	}
	return entered, release
}

func stagedSample(id string, durationMs int64) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		TriggerType: "PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE", NodeId: "edge-1", RequestId: id,
		TriggerPayload: &ipcpb.MistTrigger_ProcessBilling{ProcessBilling: &ipcpb.ProcessBillingEvent{DurationMs: durationMs}},
	}
}

func finishesWithin(t *testing.T, what string, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited behind another entry's staging fsync", what)
	}
}

// A staged entry's disk writes hold up neither the staging of another entry nor an append.
func TestTriggerWALStagingSyncDoesNotBlockOtherEntries(t *testing.T) {
	w, err := NewTriggerWAL(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entered, release := blockFirstStagingSync(w)
	staged := make(chan error, 1)
	go func() { staged <- w.Stage(stagedSample("window-a", 1000)) }()
	<-entered

	finishesWithin(t, "staging another window", func() error { return w.Stage(stagedSample("window-b", 1000)) })
	finishesWithin(t, "appending a lifecycle trigger", func() error {
		_, appendErr := w.Append(newTrigger(t, "edge-1", "USER_END", []byte("session")))
		return appendErr
	})
	finishesWithin(t, "sealing another window", func() error { return w.Seal("window-b", time.Now()) })

	close(release)
	if stageErr := <-staged; stageErr != nil {
		t.Fatal(stageErr)
	}
}

// Sealing an entry waits for its staging write in flight, so the sealed entry carries that write
// and no staged copy is left behind to be sealed a second time on restart.
func TestTriggerWALSealWaitsForStagingOfTheSameEntry(t *testing.T) {
	dir := t.TempDir()
	w, err := NewTriggerWAL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if stageErr := w.Stage(stagedSample("window-a", 1000)); stageErr != nil {
		t.Fatal(stageErr)
	}
	entered, release := blockFirstStagingSync(w)
	staged := make(chan error, 1)
	go func() { staged <- w.Stage(stagedSample("window-a", 2000)) }()
	<-entered

	sealed := make(chan error, 1)
	go func() { sealed <- w.Seal("window-a", time.Now()) }()
	select {
	case sealErr := <-sealed:
		t.Fatalf("seal finished during the staging write of the same entry: %v", sealErr)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if stageErr := <-staged; stageErr != nil {
		t.Fatal(stageErr)
	}
	if sealErr := <-sealed; sealErr != nil {
		t.Fatal(sealErr)
	}
	if w.Stage(stagedSample("window-a", 3000)) == nil {
		t.Fatal("staging a sealed entry succeeded")
	}

	reopened, err := NewTriggerWAL(dir)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := reopened.PendingBatch(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].GetProcessBilling().GetDurationMs() != 2000 {
		t.Fatalf("pending after restart = %v, want the one sealed window of 2000 ms", pending)
	}
}
