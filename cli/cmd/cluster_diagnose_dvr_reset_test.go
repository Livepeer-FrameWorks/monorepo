package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestRunDVRDiagnoseResetsFailedChaptersOfTheOwningTenantBeforeTheReport(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-eu"},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
		reset: &foghornpb.ResetFailedDVRChaptersResponse{Chapters: []*foghornpb.ResetDVRChapter{
			{ChapterId: "ch-1", FinalizeAttempts: 5},
		}},
	}
	var buf bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{ResetFailedChapters: true, ChapterID: " ch-1 "}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(src.calls, ",") != "reset@foghorn-eu,diagnose@foghorn-eu" {
		t.Fatalf("calls = %v, want the reset on the origin cell before the report", src.calls)
	}
	if src.resetReq.GetTenantId() != "tenant-a" || src.resetReq.GetDvrHash() != "dvrhash1" || src.resetReq.GetChapterId() != "ch-1" {
		t.Fatalf("reset request = %v", src.resetReq)
	}
	if src.resetJWT != "operator-jwt" {
		t.Fatalf("reset carried JWT %q, want the operator session", src.resetJWT)
	}
	if out := buf.String(); !strings.Contains(out, "Reset 1 failed chapter(s)") || !strings.Contains(out, "ch-1 (attempts=5)") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestRunDVRDiagnoseResetReportsNothingToResetAndJSON(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-eu"},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
		reset:     &foghornpb.ResetFailedDVRChaptersResponse{},
	}
	var buf bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{ResetFailedChapters: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "nothing was reset") {
		t.Fatalf("output:\n%s", buf.String())
	}

	src.reset = &foghornpb.ResetFailedDVRChaptersResponse{Chapters: []*foghornpb.ResetDVRChapter{{ChapterId: "ch-2", FinalizeAttempts: 1}}}
	buf.Reset()
	if err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", true, dvrRepair{ResetFailedChapters: true}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		ResetChapters struct {
			Chapters []struct {
				ChapterID        string `json:"chapter_id"`
				FinalizeAttempts int32  `json:"finalize_attempts"`
			} `json:"chapters"`
		} `json:"reset_failed_chapters"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ResetChapters.Chapters) != 1 || got.ResetChapters.Chapters[0].ChapterID != "ch-2" || got.ResetChapters.Chapters[0].FinalizeAttempts != 1 {
		t.Fatalf("json reset = %+v", got.ResetChapters)
	}
}

func TestRunDVRDiagnoseResetNeedsTheRecordingTenant(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, OriginClusterId: "media-eu"},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
	}
	err := runDVRDiagnose(context.Background(), &bytes.Buffer{}, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{ResetFailedChapters: true})
	if err == nil || len(src.calls) != 0 {
		t.Fatalf("err=%v calls=%v, want refused before any Foghorn call", err, src.calls)
	}
}

func TestDiagnoseDVRChapterFlagNeedsReset(t *testing.T) {
	cmd := newClusterDiagnoseDVRCmd()
	cmd.SetArgs([]string{"dvrhash1", "--chapter", "ch-1"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "--reset-failed-chapters") {
		t.Fatalf("err = %v, want --chapter refused without --reset-failed-chapters", err)
	}
	cmd = newClusterDiagnoseDVRCmd()
	cmd.SetArgs([]string{"dvrhash1", "--refinalize", "--reset-failed-chapters"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("--refinalize together with --reset-failed-chapters was accepted")
	}
}

// A reset that Foghorn applied stays reported when reading the recording
// afterwards fails, so the operator does not run it again as if it had not.
func TestRunDVRDiagnoseReportsAnAppliedResetWhenTheReportFails(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:    &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-eu"},
		manifest:    perCellFoghornManifest(),
		diagnoseErr: context.DeadlineExceeded,
		reset: &foghornpb.ResetFailedDVRChaptersResponse{Chapters: []*foghornpb.ResetDVRChapter{
			{ChapterId: "ch-1", FinalizeAttempts: 0},
		}},
	}
	var buf bytes.Buffer
	err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{ResetFailedChapters: true})
	if err == nil || !strings.Contains(err.Error(), "was applied") {
		t.Fatalf("err = %v, want the read failure to say the reset was applied", err)
	}
	if !strings.Contains(buf.String(), "Reset 1 failed chapter(s)") {
		t.Fatalf("output lost the applied reset:\n%s", buf.String())
	}
}
