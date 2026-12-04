package resolvers

import (
	"context"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/protobuf/proto"
)

// writeOnlyTokenCtx is an API token holding streams:write and no explicit
// streams:read, the scope a policy change needs.
func writeOnlyTokenCtx() context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "t1")
	return context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"streams:write"})
}

// A recording target reaches Commodore as dvr_recording_id, and the saved
// recording is read back through Commodore for a streams:write token.
func TestDoSetPlaybackPolicyRecordingTarget(t *testing.T) {
	var got *commodorepb.SetPlaybackPolicyRequest
	var refetched string
	c := &clientstest.FakeCommodore{
		SetPlaybackPolicyFn: func(_ context.Context, req *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
			got = req
			return &commodorepb.SetPlaybackPolicyResponse{DvrRecordingId: "dvrhash1", RequiresAuth: true}, nil
		},
		GetDVRRecordingFn: func(_ context.Context, id string) (*sharedpb.DVRInfo, error) {
			refetched = id
			return &sharedpb.DVRInfo{Id: proto.String("rec-uuid"), DvrHash: id}, nil
		},
	}
	recordingID := " rec-uuid "
	res, err := commoW2(c).DoSetPlaybackPolicy(writeOnlyTokenCtx(), model.SetPlaybackPolicyInput{
		DvrRecordingID: &recordingID,
		Policy:         &model.PlaybackPolicyInput{Type: model.PlaybackPolicyTypePublic},
	})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got == nil || got.GetDvrRecordingId() != "rec-uuid" || got.GetStreamId() != "" || got.GetApplyToExistingMedia() {
		t.Fatalf("request = %+v", got)
	}
	if refetched != "dvrhash1" {
		t.Fatalf("refetched %q, want the response's dvr hash", refetched)
	}
	if rec, ok := res.(*sharedpb.DVRInfo); !ok || rec.GetDvrHash() != "dvrhash1" {
		t.Fatalf("result = %T %+v, want the recording", res, res)
	}
}

// applyToExistingMedia passes through on a stream change and is refused
// locally for any other target.
func TestDoSetPlaybackPolicyApplyToExistingMedia(t *testing.T) {
	var got *commodorepb.SetPlaybackPolicyRequest
	c := &clientstest.FakeCommodore{
		SetPlaybackPolicyFn: func(_ context.Context, req *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
			got = req
			return &commodorepb.SetPlaybackPolicyResponse{StreamId: req.GetStreamId()}, nil
		},
		GetStreamFn: func(_ context.Context, id string) (*commodorepb.Stream, error) {
			return &commodorepb.Stream{StreamId: id}, nil
		},
	}
	on, off := true, false
	streamID := "s1"
	if _, err := commoW2(c).DoSetPlaybackPolicy(clientstest.AuthedCtx("t1"), model.SetPlaybackPolicyInput{
		StreamID: &streamID, ApplyToExistingMedia: &on,
		Policy: &model.PlaybackPolicyInput{Type: model.PlaybackPolicyTypePublic},
	}); err != nil {
		t.Fatalf("err: %v", err)
	}
	if !got.GetApplyToExistingMedia() || got.GetStreamId() != "s1" {
		t.Fatalf("request = %+v, want apply_to_existing_media on stream s1", got)
	}
	if _, err := commoW2(c).DoSetPlaybackPolicy(clientstest.AuthedCtx("t1"), model.SetPlaybackPolicyInput{
		StreamID: &streamID, ApplyToExistingMedia: &off,
		Policy: &model.PlaybackPolicyInput{Type: model.PlaybackPolicyTypePublic},
	}); err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.GetApplyToExistingMedia() {
		t.Fatalf("request = %+v, want the flag off", got)
	}

	clipID := "clip-1"
	recordingID := "rec-1"
	for name, input := range map[string]model.SetPlaybackPolicyInput{
		"clip":      {ClipID: &clipID},
		"recording": {DvrRecordingID: &recordingID},
	} {
		blocked := &clientstest.FakeCommodore{}
		input.ApplyToExistingMedia = &on
		input.Policy = &model.PlaybackPolicyInput{Type: model.PlaybackPolicyTypePublic}
		res, err := commoW2(blocked).DoSetPlaybackPolicy(clientstest.AuthedCtx("t1"), input)
		if err != nil {
			t.Fatalf("%s: err %v", name, err)
		}
		if _, ok := res.(*model.ValidationError); !ok {
			t.Fatalf("%s: result %T, want ValidationError", name, res)
		}
		if blocked.Calls != 0 {
			t.Fatalf("%s: reached Commodore %d times", name, blocked.Calls)
		}
	}
}

func TestPickPlaybackPolicyTargetRecording(t *testing.T) {
	recordingID, streamID := "dvrhash1", "s1"
	target, vErr := pickPlaybackPolicyTarget(model.SetPlaybackPolicyInput{DvrRecordingID: &recordingID})
	if vErr != nil || target.kind != "dvr" || target.id != "dvrhash1" {
		t.Fatalf("target = %+v, err = %v", target, vErr)
	}
	if _, vErr := pickPlaybackPolicyTarget(model.SetPlaybackPolicyInput{DvrRecordingID: &recordingID, StreamID: &streamID}); vErr == nil {
		t.Fatal("recording and stream together must be refused")
	}
}
