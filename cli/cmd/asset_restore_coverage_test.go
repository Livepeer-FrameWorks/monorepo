package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// probeOutput writes ffprobe compact output for a video track (stream 0) and
// an audio track (stream 1) whose packets cover the given runs, video in
// 40 ms packets and audio in 20 ms ones.
func probeOutput(video, audio []mediaSpan) string {
	var b strings.Builder
	b.WriteString("stream|index=0|codec_name=h264|codec_type=video\nstream|index=1|codec_name=aac|codec_type=audio\n")
	for stream, runs := range [][]mediaSpan{video, audio} {
		step := int64(40 - 20*stream)
		for _, r := range runs {
			for at := r.StartMs; at < r.EndMs; at += step {
				fmt.Fprintf(&b, "packet|stream_index=%d|pts_time=%.3f|duration_time=%.3f\n", stream, float64(at)/1000, float64(step)/1000)
			}
		}
	}
	return b.String()
}

// runPackets is the 40 ms packets of media covering runs.
func runPackets(runs []mediaSpan) []mediaSpan {
	var packets []mediaSpan
	for _, r := range runs {
		for at := r.StartMs; at < r.EndMs; at += 40 {
			packets = append(packets, mediaSpan{at, min(at+40, r.EndMs)})
		}
	}
	return packets
}

func chapterLedgerRows(n int) []*foghornpb.DVRSegmentRepairRow {
	rows := make([]*foghornpb.DVRSegmentRepairRow, 0, n)
	for i := range n {
		rows = append(rows, &foghornpb.DVRSegmentRepairRow{
			SegmentName: fmt.Sprintf("%d.ts", i), MediaStartMs: 50000 + int64(i)*6000, MediaEndMs: 50000 + int64(i+1)*6000, Reclaimed: true,
		})
	}
	return rows
}

// A row counts as held by a restored file only when every main track has
// media over the row's whole range, not when the file is long enough: a hole
// exactly at one segment, on either track, leaves that segment uncovered.
func TestCoverageNamesOnlyRowsEveryTrackHolds(t *testing.T) {
	// File timeline: the ledger's minus the chapter's media start, 50000.
	tracks, err := coverageTracksFromProbe(probeOutput(
		[]mediaSpan{{0, 12000}, {18000, 36000}}, // video lacks 2.ts
		[]mediaSpan{{0, 30000}},                 // audio lacks 5.ts
	))
	if err != nil {
		t.Fatal(err)
	}
	got := coveredLedgerRows(tracks, chapterLedgerRows(6), 50000, noLead)
	if want := []string{"0.ts", "1.ts", "3.ts", "4.ts"}; !slices.Equal(got, want) {
		t.Fatalf("covered %v, want %v: 2.ts has no video, 5.ts no audio", got, want)
	}
}

type fakeCoverageClient struct {
	plan    *foghornpb.PlanDVRSegmentRepairResponse
	settles []*foghornpb.SettleDVRSegmentRepairChapterRequest
}

func (f *fakeCoverageClient) PlanDVRSegmentRepair(context.Context, *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	return f.plan, nil
}

func (f *fakeCoverageClient) SettleDVRSegmentRepairChapter(_ context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	f.settles = append(f.settles, req)
	return &foghornpb.SettleDVRSegmentRepairChapterResponse{}, nil
}

// A row's pictures are compared at each lead named for it, and the row is
// held only under all of them: a row whose copy was never read is checked
// both without a lead and at its chapter's shared lead, so a lead assumed
// for it never makes a row whose last pictures are missing count as held.
func TestCoverageHoldsARowOnlyUnderEveryLeadNamedForIt(t *testing.T) {
	// 0.ts is 0-6000 ms of the file; its pictures run 300-6250 ms and its
	// audio 0-6000 ms. At a 300 ms lead they cover the row, without a lead
	// its last 250 ms of pictures are missing.
	tracks := [][]mediaSpan{runPackets([]mediaSpan{{300, 6250}}), runPackets([]mediaSpan{{0, 6000}})}
	rows := chapterLedgerRows(1)
	offset := rows[0].GetMediaStartMs()
	if got := coveredLedgerRows(tracks, rows, offset, func(string) []int64 { return []int64{300} }); !slices.Equal(got, []string{"0.ts"}) {
		t.Fatalf("covered %v at the copy's own 300 ms lead, want 0.ts", got)
	}
	if got := coveredLedgerRows(tracks, rows, offset, func(string) []int64 { return []int64{0, 300} }); len(got) != 0 {
		t.Fatalf("covered %v with the 300 ms lead only assumed, want nothing: without it the row's last pictures are missing", got)
	}
}

// asset restore of a chapter records, right after the publish, which ledger
// rows the file it published holds, naming them only: nothing is deleted.
func TestAssetRestoreRecordsWhatARestoredChapterHolds(t *testing.T) {
	prev := probeCoverageTracks
	// The file holds 0.ts and 1.ts, lacks 2.ts and holds 3.ts: its hole
	// places it on the ledger.
	probeCoverageTracks = func(context.Context, string) ([][]mediaSpan, error) {
		return [][]mediaSpan{runPackets([]mediaSpan{{0, 12000}, {18000, 24000}})}, nil
	}
	t.Cleanup(func() { probeCoverageTracks = prev })
	fake := &fakeCoverageClient{plan: &foghornpb.PlanDVRSegmentRepairResponse{Chapters: []*foghornpb.DVRSegmentRepairChapter{{
		ChapterId: "c1", PlaybackArtifactHash: "pb1", ActualMediaStartMs: 50000,
		UnrecordedRestoreAttemptId: "attempt-1", Ledger: chapterLedgerRows(4),
	}}}}
	identity := &commodorepb.AdminResolveAssetResponse{TenantId: "t", ArtifactHash: "pb1", DvrHash: "dvr1"}
	var out bytes.Buffer
	if err := recordRestoredChapterCoverage(context.Background(), &out, fake, identity, "/backup.mkv", "attempt-1"); err != nil {
		t.Fatal(err)
	}
	if len(fake.settles) != 1 {
		t.Fatalf("settles %v, want one", fake.settles)
	}
	s := fake.settles[0]
	if s.GetRestoreAttemptId() != "attempt-1" || len(s.GetSegmentNames()) != 0 || !slices.Equal(s.GetCoveredSegmentNames(), []string{"0.ts", "1.ts", "3.ts"}) {
		t.Fatalf("settle %v, want 0.ts, 1.ts and 3.ts covered by attempt-1 and no copy deleted", s)
	}
	if s.GetMediaStartMs() != 50000 || s.GetMediaEndMs() != 74000 {
		t.Fatalf("settle span [%d,%d), want the file's [50000,74000) on the ledger timeline", s.GetMediaStartMs(), s.GetMediaEndMs())
	}
	// Another restore of the chapter, or another artifact, records nothing.
	fake.settles = nil
	if err := recordRestoredChapterCoverage(context.Background(), &out, fake, identity, "/backup.mkv", "attempt-2"); err != nil || len(fake.settles) != 0 {
		t.Fatalf("a restore Foghorn does not list recorded %v (err %v)", fake.settles, err)
	}
}

// A restored file is placed on the ledger only by its own timestamps: a file
// that lacks the chapter's first 12 s of equal segments fits the ledger at
// three offsets, so nothing is recorded, and no row is named covered that the
// file may not hold.
func TestCoverageRecordsNothingWhereTheFileCannotBePlaced(t *testing.T) {
	prev := probeCoverageTracks
	probeCoverageTracks = func(context.Context, string) ([][]mediaSpan, error) {
		return [][]mediaSpan{runPackets([]mediaSpan{{0, 24000}})}, nil
	}
	t.Cleanup(func() { probeCoverageTracks = prev })
	fake := &fakeCoverageClient{}
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", ActualMediaStartMs: 50000, Ledger: chapterLedgerRows(6)}
	var out bytes.Buffer
	if err := recordChapterCoverage(context.Background(), &out, fake, "t", "dvr1", chapter, "/backup.mkv", "attempt-1"); err != nil {
		t.Fatal(err)
	}
	if len(fake.settles) != 0 {
		t.Fatalf("recorded %v for a file whose place on the ledger is not proven", fake.settles[0].GetCoveredSegmentNames())
	}
	if !strings.Contains(out.String(), "cannot be proven") {
		t.Fatalf("output does not say why nothing was recorded:\n%s", out.String())
	}
}

// A row as short as the tolerance is held only by media inside it: a 90 ms
// last segment past the file's end is not covered.
func TestCoverageNeedsMediaInsideAShortRow(t *testing.T) {
	rows := append(chapterLedgerRows(4), &foghornpb.DVRSegmentRepairRow{SegmentName: "4.ts", MediaStartMs: 74000, MediaEndMs: 74090})
	tracks := [][]mediaSpan{runPackets([]mediaSpan{{0, 24000}})}
	offset, ok := fileLedgerOffset(tracks[0], rows)
	if !ok || offset != 50000 {
		t.Fatalf("offset %d (proven %v), want 50000", offset, ok)
	}
	if got := coveredLedgerRows(tracks, rows, offset, noLead); !slices.Equal(got, []string{"0.ts", "1.ts", "2.ts", "3.ts"}) {
		t.Fatalf("covered %v, want 0.ts-3.ts without the 90 ms 4.ts past the file's end", got)
	}
}
