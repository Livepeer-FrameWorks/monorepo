package control

import (
	"context"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/ingesterrors"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A viewer decision Foghorn cannot make is answered with the internal code
// and the use-grant action. The internal code is what keeps an older
// Helmsman, which does not know the action, at its unavailable answer.
func TestUseGrantAnswerCarriesTheInternalCode(t *testing.T) {
	for _, triggerType := range []string{"PLAY_REWRITE", "USER_NEW"} {
		got := blockingTriggerErrorResponse("request", triggerType, fmt.Errorf("resolve: %w", &PlaybackUndecided{Message: "commodore unreachable"}))
		if !got.GetAbort() || got.GetErrorCode() != ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL || got.GetAction() != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT {
			t.Fatalf("%s response = %v, want abort, internal code and use-grant", triggerType, got)
		}
		if got.GetReason() != "control_plane_unavailable" {
			t.Fatalf("%s reason = %q, want control_plane_unavailable", triggerType, got.GetReason())
		}
		timedOut := blockingTriggerErrorResponse("request", triggerType, &PlaybackUndecided{Message: "slow", Cause: context.DeadlineExceeded})
		if timedOut.GetReason() != "control_plane_timeout" {
			t.Fatalf("%s timeout reason = %q, want control_plane_timeout", triggerType, timedOut.GetReason())
		}
	}
	other := blockingTriggerErrorResponse("request", "STREAM_SOURCE", &PlaybackUndecided{Message: "commodore unreachable"})
	if other.GetAction() != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED {
		t.Fatalf("STREAM_SOURCE response = %v, want no use-grant outside viewer triggers", other)
	}
}

// A use-grant answer is never a final outcome: a redelivery must run the
// handler again, because the fault may be gone. It stays retryable even when
// its cause is an error that is final on its own.
func TestUseGrantAnswerIsNotReplayedAsFinal(t *testing.T) {
	terminal := ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INVALID_STREAM_KEY, "terminal")
	if _, retryable := classifyTriggerError(terminal); retryable {
		t.Fatal("fixture: the cause must be final on its own")
	}
	code, retryable := classifyTriggerError(&PlaybackUndecided{Message: "cannot decide", Cause: terminal})
	if !retryable || code != ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE {
		t.Fatalf("use-grant classified as %s retryable=%v, want a retryable downstream fault", code, retryable)
	}
}
