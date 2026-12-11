package control

import (
	"context"
	"errors"
	"strings"
	"time"

	"frameworks/api_balancing/internal/playbackdiag"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// playbackOutcomes counts the refusals, use-grant and unavailable answers this
// replica gives for `cluster diagnose playback`; tests replace it.
var playbackOutcomes = playbackdiag.Default

// recordPlaybackAnswer counts an error answer to a viewer trigger (PLAY_REWRITE
// or USER_NEW): a refusal with its reason, a use-grant answer, or an
// unavailable answer with the reason playbackUnavailableReason gives err.
func recordPlaybackAnswer(trigger *ipcpb.MistTrigger, response *ipcpb.MistTriggerResponse, err error) {
	if trigger == nil || response == nil {
		return
	}
	stream := ""
	switch trigger.GetTriggerType() {
	case string(mist.TriggerPlayRewrite):
		stream = trigger.GetPlayRewrite().GetRequestedStream()
	case string(mist.TriggerUserNew):
		stream = trigger.GetViewerConnect().GetStreamName()
	default:
		return
	}
	outcome := playbackdiag.Outcome{Stream: stream, Node: trigger.GetNodeId(), At: time.Now()}
	switch {
	case response.GetAction() == ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT:
		outcome.Kind, outcome.Reason = playbackdiag.KindUseGrant, strings.ToLower(trigger.GetTriggerType())
	case response.GetReason() != "":
		outcome.Kind, outcome.Reason = playbackdiag.KindRefusal, response.GetReason()
	case response.GetAbort() && (response.GetErrorCode() == ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL ||
		response.GetErrorCode() == ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT):
		outcome.Kind, outcome.Reason = playbackdiag.KindUnavailable, playbackUnavailableReason(err)
		if controlMetrics != nil && controlMetrics.PlaybackUnavailable != nil {
			controlMetrics.PlaybackUnavailable.WithLabelValues(trigger.GetTriggerType(), outcome.Reason).Inc()
		}
	default:
		return
	}
	playbackOutcomes.Record(outcome)
}

// playbackUnavailableReason names why a viewer request was answered as
// unavailable, from a fixed set: <stage>_timeout or <stage>_failed for a
// PlaybackUnavailable, source_starting, stale_connection, timeout or internal.
func playbackUnavailableReason(err error) string {
	switch {
	case errors.Is(err, ErrLiveSourceStarting):
		return "source_starting"
	case errors.Is(err, errStreamNotCurrent):
		return "stale_connection"
	}
	timedOut := errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded
	if unavailable, ok := errors.AsType[*PlaybackUnavailable](err); ok {
		switch unavailable.Stage {
		case PlaybackStageBilling, PlaybackStagePlacement, PlaybackStageViewer, PlaybackStageSource:
			if timedOut {
				return unavailable.Stage + "_timeout"
			}
			return unavailable.Stage + "_failed"
		}
	}
	if timedOut {
		return "timeout"
	}
	return "internal"
}
