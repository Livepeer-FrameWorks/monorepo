package control

import (
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/ingesterrors"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A stream that is offline is a decision about the request: the viewer is
// denied with that reason. Helmsman turns the internal and timeout codes into
// "handler unavailable", which players retry, so only a fault or a stream that
// is still starting may use them.
func TestBlockingTriggerErrorResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		code   ipcpb.IngestErrorCode
		action ipcpb.MistTriggerAction
		reason string
	}{
		"offline stream": {fmt.Errorf("playback placement admission failed for connector %q: %w", "HTTP", ErrLiveSourceOffline),
			ipcpb.IngestErrorCode_INGEST_ERROR_NONE, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "offline"},
		"owner suspended": {fmt.Errorf("playback: %w", &PlaybackRefusal{Reason: "owner_suspended", Message: "stream unavailable - owner account suspended"}),
			ipcpb.IngestErrorCode_INGEST_ERROR_NONE, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "owner_suspended"},
		"starting stream": {fmt.Errorf("resolve: %w", ErrLiveSourceStarting),
			ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED, ""},
		"placement denied": {ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED, "denied"),
			ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED, ""},
		"timeout": {ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT, "slow"),
			ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED, ""},
		"untyped failure": {errors.New("unexpected payload"),
			ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := blockingTriggerErrorResponse("request", "PLAY_REWRITE", tc.err)
			if !got.GetAbort() || got.GetRequestId() != "request" || got.GetResponse() != "" {
				t.Fatalf("response = %v, want an abort for the request without a value", got)
			}
			if got.GetErrorCode() != tc.code || got.GetAction() != tc.action || got.GetReason() != tc.reason {
				t.Errorf("code %s, action %s, reason %q; want %s, %s, %q", got.GetErrorCode(), got.GetAction(), got.GetReason(), tc.code, tc.action, tc.reason)
			}
		})
	}
	// MistServer accepts a denial only from some triggers. An offline source
	// stays a handler failure for the others, and their on-fail setting decides.
	other := blockingTriggerErrorResponse("request", "STREAM_SOURCE", ErrLiveSourceOffline)
	if other.GetErrorCode() != ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL || other.GetAction() != ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_UNSPECIFIED {
		t.Errorf("STREAM_SOURCE response = %v, want the internal code without an action", other)
	}
}

// An offline answer to STREAM_SOURCE is an action with its reason. MistServer
// reads the value of a response that has an action as the source to open, so
// an "offline:" value would be opened as a source.
func TestBlockingTriggerResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		trigger, text string
		abort         bool
		action        ipcpb.MistTriggerAction
		value, reason string
	}{
		"offline source":         {"STREAM_SOURCE", OfflineNotPlaced, false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_OFFLINE, "", "not_placed"},
		"offline, another cause": {"STREAM_SOURCE", OfflineUnavailable, false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_OFFLINE, "", "unavailable"},
		"source":                 {"STREAM_SOURCE", "push://", false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "push://", ""},
		"configured source":      {"STREAM_SOURCE", "", false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_CONFIGURED, "", ""},
		"playback mapping":       {"PLAY_REWRITE", "live+stream", false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "live+stream", ""},
		"a stream named offline": {"PLAY_REWRITE", "offline:x", false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_VALUE, "offline:x", ""},
		"no playback mapping":    {"PLAY_REWRITE", "", false, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "", ""},
		"aborted":                {"STREAM_SOURCE", "", true, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := blockingTriggerResponse("request", tc.trigger, tc.text, tc.abort)
			if got.GetAction() != tc.action || got.GetResponse() != tc.value || got.GetReason() != tc.reason || got.GetAbort() != tc.abort {
				t.Errorf("action %s, value %q, reason %q, abort %t; want %s, %q, %q, %t",
					got.GetAction(), got.GetResponse(), got.GetReason(), got.GetAbort(), tc.action, tc.value, tc.reason, tc.abort)
			}
		})
	}
}

// A viewer asking for an offline stream or a refused publisher is a decision
// about the request, logged at info; only processing faults log at error.
func TestMistTriggerRefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"offline stream", fmt.Errorf("playback placement admission failed for connector %q: %w", "HTTP", ErrLiveSourceOffline), true},
		{"starting stream", fmt.Errorf("resolve: %w", ErrLiveSourceStarting), true},
		{"owner out of balance", &PlaybackRefusal{Reason: "payment_required", Message: "payment required"}, true},
		{"invalid stream key", ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INVALID_STREAM_KEY, "invalid"), true},
		{"placement denied", fmt.Errorf("push: %w", ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED, "denied")), true},
		{"internal ingest error", ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "db down"), false},
		{"timeout", ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT, "slow"), false},
		{"untyped failure", errors.New("unexpected payload"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mistTriggerRefusal(tc.err); got != tc.want {
				t.Fatalf("mistTriggerRefusal = %v, want %v", got, tc.want)
			}
		})
	}
}
