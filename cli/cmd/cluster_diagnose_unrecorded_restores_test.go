package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeUnrecordedRestoreSource struct {
	manifest *inventory.Manifest
	failing  string
	calls    []string
}

func (f *fakeUnrecordedRestoreSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeUnrecordedRestoreSource) ListUnrecordedRestoreChapters(_ context.Context, entry string, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error) {
	f.calls = append(f.calls, entry)
	if req.GetLimit() != 5 {
		return nil, errors.New("limit was not passed on")
	}
	if entry == f.failing {
		return nil, errors.New("cell unreachable")
	}
	at := timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return &foghornpb.ListUnrecordedRestoreChaptersResponse{Chapters: []*foghornpb.UnrecordedRestoreChapter{
		{TenantId: "t1", DvrHash: "dvr-a", ChapterId: "c1", RestoredAt: at, RestoredDurationMs: 18000},
		{TenantId: "t1", DvrHash: "dvr-a", ChapterId: "c2", RestoredAt: at, RestoredDurationMs: 60000},
	}, Truncated: true}, nil
}

// The listing reads every cell and names each recording to record, without a
// DVR hash to start from.
func TestUnrecordedRestoreDiagnoseListsEveryCell(t *testing.T) {
	src := &fakeUnrecordedRestoreSource{manifest: perCellFoghornManifest(), failing: "foghorn-eu"}
	var out bytes.Buffer
	err := runUnrecordedRestoreDiagnose(t.Context(), &out, src, "operator-jwt", "", &foghornpb.ListUnrecordedRestoreChaptersRequest{Limit: 5}, false)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("error = %v, want one of two cells failed", err)
	}
	if !slices.Equal(src.calls, []string{"foghorn-eu", "foghorn-us"}) {
		t.Fatalf("calls = %v, want both enabled cells", src.calls)
	}
	for _, want := range []string{"cell unreachable", "dvr dvr-a chapter c1 tenant=t1 restored=2026-01-02T03:04:05Z duration=18000ms",
		"2 chapters in 1 recordings", "frameworks asset restore-segments <dvr-hash> --apply", "more chapters than --limit"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
