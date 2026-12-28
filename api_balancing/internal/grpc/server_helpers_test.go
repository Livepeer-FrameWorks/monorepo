package grpc

import (
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// The registered retention wins, the start request bounds a recording without
// one, and a retention nobody named is unknown rather than a default.
func TestDVRRetentionDays(t *testing.T) {
	seven, zero := int32(7), int32(0)
	cases := []struct {
		name       string
		registered *int32
		policy     *sharedpb.DVRPolicy
		want       int32
		known      bool
	}{
		{"nothing named", nil, nil, 0, false},
		{"policy without retention", nil, &sharedpb.DVRPolicy{}, 0, false},
		{"policy value", nil, &sharedpb.DVRPolicy{RecordingRetentionDays: &seven}, 7, true},
		{"policy keep forever", nil, &sharedpb.DVRPolicy{RecordingRetentionDays: &zero}, 0, true},
		{"registered value wins", &seven, &sharedpb.DVRPolicy{RecordingRetentionDays: &zero}, 7, true},
		{"registered keep forever wins", &zero, &sharedpb.DVRPolicy{RecordingRetentionDays: &seven}, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, known := dvrRetentionDays(tc.registered, tc.policy); got != tc.want || known != tc.known {
				t.Fatalf("dvrRetentionDays = %d, %v, want %d, %v", got, known, tc.want, tc.known)
			}
		})
	}
}

// TestClipProcessingSourceKind pins the enum→label mapping that tags a clip's
// processing source. Each known kind maps to its stable string; any
// unrecognized/unspecified kind maps to "" so a new enum value never silently
// inherits another kind's routing label.
func TestClipProcessingSourceKind(t *testing.T) {
	cases := []struct {
		kind ipcpb.ClipPullRequest_SourceKind
		want string
	}{
		{ipcpb.ClipPullRequest_SOURCE_KIND_LIVE, "live"},
		{ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING, "dvr_rolling"},
		{ipcpb.ClipPullRequest_SOURCE_KIND_CHAPTER, "chapter"},
		{ipcpb.ClipPullRequest_SOURCE_KIND_UNSPECIFIED, ""},
	}
	for _, tc := range cases {
		if got := clipProcessingSourceKind(tc.kind); got != tc.want {
			t.Fatalf("clipProcessingSourceKind(%v) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}
