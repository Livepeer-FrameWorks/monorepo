package control

import (
	"strings"
	"time"

	"frameworks/api_balancing/internal/playbackdiag"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// playbackOutcomes counts the refusals and use-grant answers this replica
// gives for `cluster diagnose playback`; tests replace it.
var playbackOutcomes = playbackdiag.Default

// recordPlaybackAnswer counts an error answer to a viewer trigger when it is
// a refusal with a reason (PLAY_REWRITE) or a use-grant answer (PLAY_REWRITE
// or USER_NEW). Retryable faults are not counted.
func recordPlaybackAnswer(trigger *ipcpb.MistTrigger, response *ipcpb.MistTriggerResponse) {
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
	default:
		return
	}
	playbackOutcomes.Record(outcome)
}
