package tools

import (
	"context"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

func recordingPolicyCommodore(got **commodorepb.SetPlaybackPolicyRequest) *clientstest.FakeCommodore {
	return &clientstest.FakeCommodore{
		SetPlaybackPolicyFn: func(_ context.Context, req *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
			*got = req
			if req.GetDvrRecordingId() != "" {
				return &commodorepb.SetPlaybackPolicyResponse{DvrRecordingId: "dvrhash1", RequiresAuth: req.GetType() != "public"}, nil
			}
			return &commodorepb.SetPlaybackPolicyResponse{StreamId: req.GetStreamId()}, nil
		},
	}
}

// set_playback_policy and clear_playback_policy take a recording target and
// return its dvr hash.
func TestPlaybackPolicyToolsRecordingTarget(t *testing.T) {
	var got *commodorepb.SetPlaybackPolicyRequest
	sc := clientstest.Clients(clientstest.WithCommodore(recordingPolicyCommodore(&got)))

	res, out, err := handleSetPlaybackPolicy(clientstest.AuthedCtx("t1"), SetPlaybackPolicyInput{
		DvrRecordingID: "rec-1", Type: "jwt", Confirm: "SET PLAYBACK POLICY",
	}, sc, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("set: err=%v text=%s", err, extractToolText(res))
	}
	if got.GetDvrRecordingId() != "rec-1" || got.GetType() != "jwt" || got.GetApplyToExistingMedia() {
		t.Fatalf("set request = %+v", got)
	}
	if r, ok := out.(PlaybackPolicyResult); !ok || r.DvrRecordingID != "dvrhash1" || !r.RequiresAuth {
		t.Fatalf("set result = %+v", out)
	}

	res, out, err = handleClearPlaybackPolicy(clientstest.AuthedCtx("t1"), ClearPlaybackPolicyInput{
		DvrRecordingID: "rec-1", Confirm: "CLEAR PLAYBACK POLICY",
	}, sc, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("clear: err=%v text=%s", err, extractToolText(res))
	}
	if got.GetDvrRecordingId() != "rec-1" || got.GetType() != "public" {
		t.Fatalf("clear request = %+v", got)
	}
	if r, ok := out.(PlaybackPolicyResult); !ok || r.DvrRecordingID != "dvrhash1" || r.RequiresAuth {
		t.Fatalf("clear result = %+v", out)
	}
}

// apply_to_existing_media reaches Commodore on a stream change from both tools
// and is refused before Commodore for any other target.
func TestPlaybackPolicyToolsApplyToExistingMedia(t *testing.T) {
	var got *commodorepb.SetPlaybackPolicyRequest
	sc := clientstest.Clients(clientstest.WithCommodore(recordingPolicyCommodore(&got)))

	if res, _, err := handleSetPlaybackPolicy(clientstest.AuthedCtx("t1"), SetPlaybackPolicyInput{
		StreamID: "s1", ApplyToExistingMedia: true, Type: "public", Confirm: "SET PLAYBACK POLICY",
	}, sc, clientstest.DiscardLogger()); err != nil || res.IsError {
		t.Fatalf("set: err=%v text=%s", err, extractToolText(res))
	}
	if !got.GetApplyToExistingMedia() || got.GetStreamId() != "s1" {
		t.Fatalf("set request = %+v", got)
	}
	got = nil
	if res, _, err := handleClearPlaybackPolicy(clientstest.AuthedCtx("t1"), ClearPlaybackPolicyInput{
		StreamID: "s1", ApplyToExistingMedia: true, Confirm: "CLEAR PLAYBACK POLICY",
	}, sc, clientstest.DiscardLogger()); err != nil || res.IsError {
		t.Fatalf("clear: err=%v text=%s", err, extractToolText(res))
	}
	if !got.GetApplyToExistingMedia() || got.GetType() != "public" {
		t.Fatalf("clear request = %+v", got)
	}

	blocked := &clientstest.FakeCommodore{}
	blockedClients := clientstest.Clients(clientstest.WithCommodore(blocked))
	res, _, err := handleSetPlaybackPolicy(clientstest.AuthedCtx("t1"), SetPlaybackPolicyInput{
		DvrRecordingID: "rec-1", ApplyToExistingMedia: true, Type: "public", Confirm: "SET PLAYBACK POLICY",
	}, blockedClients, clientstest.DiscardLogger())
	if err != nil || !res.IsError || !strings.Contains(extractToolText(res), "apply_to_existing_media") {
		t.Fatalf("set on recording with flag: err=%v text=%s", err, extractToolText(res))
	}
	res, _, err = handleClearPlaybackPolicy(clientstest.AuthedCtx("t1"), ClearPlaybackPolicyInput{
		ClipID: "clip-1", ApplyToExistingMedia: true, Confirm: "CLEAR PLAYBACK POLICY",
	}, blockedClients, clientstest.DiscardLogger())
	if err != nil || !res.IsError || !strings.Contains(extractToolText(res), "apply_to_existing_media") {
		t.Fatalf("clear on clip with flag: err=%v text=%s", err, extractToolText(res))
	}
	if blocked.Calls != 0 {
		t.Fatalf("refused calls reached Commodore %d times", blocked.Calls)
	}
}

// Both tool descriptions tell an agent what a stream change reaches.
func TestPlaybackPolicyToolDescriptionsExplainStreamScope(t *testing.T) {
	for _, want := range []string{"still running", "apply_to_existing_media", "replaces any policies", "uploaded VODs never change"} {
		if !strings.Contains(playbackPolicyScopeDescription, want) {
			t.Fatalf("scope description lacks %q", want)
		}
	}
}
