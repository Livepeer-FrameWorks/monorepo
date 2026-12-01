package control

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/proto"
)

// resetUpdateAttempts forgets the attempts of other tests.
func resetUpdateAttempts(t *testing.T) {
	t.Helper()
	reset := func() {
		updateAttempts.mu.Lock()
		defer updateAttempts.mu.Unlock()
		updateAttempts.byID, updateAttempts.finished = nil, nil
	}
	reset()
	t.Cleanup(reset)
}

// startUpdates handles one update for each id at the same time, all for the
// same files, and returns the channel of their results.
func startUpdates(artifacts *artifactServer, ids ...string) <-chan *ipcpb.ControlMessage {
	results := make(chan *ipcpb.ControlMessage, len(ids))
	for _, id := range ids {
		go handleDesiredStateUpdate(context.Background(), logging.NewLogger(), id, artifacts.update("release-1", "/same"), func(msg *ipcpb.ControlMessage) error {
			results <- msg
			return nil
		})
	}
	return results
}

func TestUpdateAttemptRunsOnce(t *testing.T) {
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	resetUpdateAttempts(t)
	artifacts := startArtifactServer(t, "/same")

	running := startUpdates(artifacts, "attempt-1", "attempt-1")
	await(t, artifacts.requested, "the download")
	select {
	case <-artifacts.requested:
		t.Fatal("the same attempt ran twice at once")
	case <-running:
		t.Fatal("a result arrived before the attempt finished")
	case <-time.After(500 * time.Millisecond):
	}
	close(artifacts.release["/same"])
	want := await(t, running, "the first result")
	results := []*ipcpb.ControlMessage{
		await(t, running, "the result for the repeat"),
		await(t, startUpdates(artifacts, "attempt-1"), "the result for the late repeat"),
	}
	for _, got := range results {
		if got.GetRequestId() != "attempt-1" || !proto.Equal(got.GetUpdateApplyResult(), want.GetUpdateApplyResult()) {
			t.Errorf("repeat got %v, want %v", got, want)
		}
	}
	select {
	case <-artifacts.requested:
		t.Error("a repeated attempt ran again")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestUpdatesForTheSameFilesAreSeparateAttempts(t *testing.T) {
	for name, ids := range map[string][]string{"different ids": {"attempt-1", "attempt-2"}, "no ids": {"", ""}} {
		t.Run(name, func(t *testing.T) {
			appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
			resetUpdateAttempts(t)
			artifacts := startArtifactServer(t, "/same")
			running := startUpdates(artifacts, ids...)
			await(t, artifacts.requested, "the first download")
			select {
			case <-artifacts.requested:
				t.Fatal("both attempts ran at once")
			case <-time.After(500 * time.Millisecond):
			}
			close(artifacts.release["/same"])
			await(t, artifacts.requested, "the second download")
			got := map[string]int{}
			for range ids {
				got[await(t, running, "a result").GetRequestId()]++
			}
			want := map[string]int{}
			for _, id := range ids {
				want[id]++
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("results for ids %v, want %v", got, want)
			}
		})
	}
}

func TestUpdateAttemptLogKeepsRunningAndRecentAttempts(t *testing.T) {
	var log updateAttemptLog
	running, _ := log.begin("running")
	for i := range finishedUpdateAttempts + 1 {
		id := fmt.Sprintf("finished-%d", i)
		attempt, first := log.begin(id)
		if !first {
			t.Fatalf("%s is not new", id)
		}
		log.finish(id, attempt, &ipcpb.UpdateApplyResult{TargetRelease: id})
	}
	if again, first := log.begin("running"); first || again != running {
		t.Error("the running attempt was forgotten")
	}
	if len(log.byID) != finishedUpdateAttempts+1 || len(log.finished) != finishedUpdateAttempts {
		t.Errorf("%d attempts and %d finished ones are kept", len(log.byID), len(log.finished))
	}
	if again, first := log.begin("finished-1"); first || again.result.GetTargetRelease() != "finished-1" {
		t.Error("a recent attempt was forgotten")
	}
	if _, first := log.begin("finished-0"); !first {
		t.Error("the oldest attempt is still kept")
	}
}

// Every waiter sees the result, also under the race detector.
func TestUpdateAttemptLogGivesTheResultToEveryWaiter(t *testing.T) {
	var log updateAttemptLog
	attempt, _ := log.begin("attempt")
	var waiters sync.WaitGroup
	for range 8 {
		again, first := log.begin("attempt")
		if first {
			t.Fatal("a repeat counted as new")
		}
		waiters.Go(func() {
			<-again.done
			if again.result.GetTargetRelease() != "release-1" {
				t.Errorf("result %v", again.result)
			}
		})
	}
	log.finish("attempt", attempt, &ipcpb.UpdateApplyResult{TargetRelease: "release-1"})
	waiters.Wait()
}
