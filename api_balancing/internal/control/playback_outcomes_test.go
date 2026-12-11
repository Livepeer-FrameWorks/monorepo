package control

import (
	"context"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/playbackdiag"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every PLAY_REWRITE refusal, use-grant answer and unavailable answer is
// counted for `cluster diagnose playback` with its stream, edge and reason. An
// unavailable answer carries the stage that failed, so a retryable fault is
// never an unexplained 503.
func TestPlaybackRefusalsUseGrantAndUnavailableAnswersAreCounted(t *testing.T) {
	recorder := playbackdiag.New(playbackdiag.Options{MaxSeries: 100})
	saved := playbackOutcomes
	playbackOutcomes = recorder
	t.Cleanup(func() { playbackOutcomes = saved })

	play := func(stream string) *ipcpb.MistTrigger {
		return &ipcpb.MistTrigger{TriggerType: "PLAY_REWRITE", NodeId: "edge-7", TriggerPayload: &ipcpb.MistTrigger_PlayRewrite{PlayRewrite: &ipcpb.ViewerResolveTrigger{RequestedStream: stream}}}
	}
	userNew := &ipcpb.MistTrigger{TriggerType: "USER_NEW", NodeId: "edge-8", TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{StreamName: "live+abc"}}}

	for _, tc := range []struct {
		trigger *ipcpb.MistTrigger
		err     error
	}{
		{play("pbabc"), &PlaybackRefusal{Reason: "owner_suspended", Message: "suspended"}},
		{play("pbabc"), &PlaybackRefusal{Reason: "owner_suspended", Message: "suspended"}},
		{play("pbabc"), fmt.Errorf("prepare: %w", ErrLiveSourceOffline)},
		{play("pbabc"), &PlaybackUndecided{Message: "commodore unreachable"}},
		{userNew, &PlaybackUndecided{Message: "policy unreadable"}},
		{play("pbabc"), &PlaybackUnavailable{Stage: PlaybackStageBilling, Err: fmt.Errorf("billing authority unavailable")}},
		{play("pbabc"), &PlaybackUnavailable{Stage: PlaybackStagePlacement, Err: fmt.Errorf("placement: %w", context.DeadlineExceeded)}},
		{play("pbabc"), &PlaybackUnavailable{Stage: PlaybackStagePlacement, Err: fmt.Errorf("placement: %w", ErrLiveSourceStarting)}},
		{play("pbabc"), fmt.Errorf("lookup: %w", context.DeadlineExceeded)},
		{play("pbabc"), fmt.Errorf("unexpected")},
		{play("pbabc"), errStreamNotCurrent},
	} {
		response := blockingTriggerErrorResponse("r", tc.trigger.GetTriggerType(), tc.err)
		recordPlaybackAnswer(tc.trigger, response, tc.err)
	}
	got := map[string]int64{}
	for _, row := range recorder.Read(nil, time.Time{}) {
		got[row.Stream+"|"+row.Node+"|"+row.Kind+"|"+row.Reason] += row.Count
	}
	want := map[string]int64{
		"pbabc|edge-7|refusal|owner_suspended":       2,
		"pbabc|edge-7|refusal|offline":               1,
		"pbabc|edge-7|use_grant|play_rewrite":        1,
		"live+abc|edge-8|use_grant|user_new":         1,
		"pbabc|edge-7|unavailable|billing_failed":    1,
		"pbabc|edge-7|unavailable|placement_timeout": 1,
		"pbabc|edge-7|unavailable|source_starting":   1,
		"pbabc|edge-7|unavailable|timeout":           1,
		"pbabc|edge-7|unavailable|internal":          1,
		"pbabc|edge-7|unavailable|stale_connection":  1,
	}
	if len(got) != len(want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("counted %v, want %v", got, want)
		}
	}
}
