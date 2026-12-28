package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// fakeSegmentRepair is a recording whose ledger has rows a_1_1..a_1_4 and
// a_1_7..a_1_8, 6 s each from t0, with a_1_5 and a_1_6 missing.
type fakeSegmentRepair struct {
	t0       int64
	ledger   map[string][2]int64
	commits  []*foghornpb.CommitDVRSegmentRepairRequest
	reclaim  bool
	settled  []*foghornpb.SettleDVRSegmentRepairChapterRequest
	settledN map[string]bool
}

func newFakeSegmentRepair() *fakeSegmentRepair {
	f := &fakeSegmentRepair{t0: 1_796_000_000_000, ledger: map[string][2]int64{}, settledN: map[string]bool{}}
	for _, n := range []int64{1, 2, 3, 4, 7, 8} {
		f.ledger[segName(n)] = [2]int64{f.t0 + (n-1)*6000, f.t0 + n*6000}
	}
	return f
}

func segName(n int64) string { return "a_1_" + string(rune('0'+n)) + ".ts" }

func (f *fakeSegmentRepair) PlanDVRSegmentRepair(_ context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	resp := &foghornpb.PlanDVRSegmentRepairResponse{LedgerRows: int64(len(f.ledger))}
	for _, file := range req.GetFiles() {
		if _, ok := f.ledger[file.GetSegmentName()]; ok {
			resp.InLedger = append(resp.InLedger, file.GetSegmentName())
			continue
		}
		resp.Candidates = append(resp.Candidates, &foghornpb.DVRSegmentRepairCandidate{SegmentName: file.GetSegmentName(), SizeBytes: file.GetSizeBytes(), UploadUrl: "http://upload.invalid/" + file.GetSegmentName()})
	}
	_, has5 := f.ledger[segName(5)]
	if !has5 {
		resp.Gaps = []*foghornpb.DVRLedgerGap{{StartMs: f.t0 + 24000, EndMs: f.t0 + 36000, Before: segName(4), After: segName(7)}}
	}
	// a_1_4's stored media ties the media timeline to the wall clock.
	resp.Anchors = []*foghornpb.DVRSegmentRepairAnchor{{SegmentName: segName(4), MediaStartMs: f.t0 + 18000, DownloadUrl: "http://stored.invalid/" + segName(4)}}
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", PlaybackArtifactHash: "p1", StartMs: f.t0, EndMs: f.t0 + 48000, ActualMediaStartMs: f.t0, State: "finalized"}
	if f.reclaim {
		chapter.State = "reclaimed"
		for _, n := range []int64{5, 6} {
			if span, ok := f.ledger[segName(n)]; ok && !f.settledN[segName(n)] {
				chapter.Lacking = append(chapter.Lacking, &foghornpb.DVRSegmentRepairRow{SegmentName: segName(n), MediaStartMs: span[0], MediaEndMs: span[1], DownloadUrl: "http://stored.invalid/" + segName(n)})
			}
		}
	}
	resp.Chapters = []*foghornpb.DVRSegmentRepairChapter{chapter}
	return resp, nil
}

func (f *fakeSegmentRepair) CommitDVRSegmentRepair(_ context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	f.commits = append(f.commits, req)
	resp := &foghornpb.CommitDVRSegmentRepairResponse{RepairId: "r1"}
	for _, s := range req.GetSegments() {
		f.ledger[s.GetSegmentName()] = [2]int64{s.GetMediaStartMs(), s.GetMediaEndMs()}
		resp.Inserted = append(resp.Inserted, s.GetSegmentName())
	}
	return resp, nil
}

func (f *fakeSegmentRepair) SettleDVRSegmentRepairChapter(_ context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	f.settled = append(f.settled, req)
	for _, n := range req.GetSegmentNames() {
		f.settledN[n] = true
	}
	return &foghornpb.SettleDVRSegmentRepairChapterResponse{Reclaimed: int64(len(req.GetSegmentNames()))}, nil
}

// stubSegmentMedia gives every copy in dir a media timeline 5 s ahead of the
// wall clock: a_1_N starts at (N-1)*6 s + 5 s.
func stubSegmentMedia(t *testing.T, dir string, names ...int64) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, segName(n)), []byte("ts"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prev := probeSegmentMedia
	probeSegmentMedia = func(_ context.Context, source string) (int64, int64, error) {
		base := filepath.Base(source)
		n := int64(base[4] - '0')
		return (n-1)*6000 + 5000, n*6000 + 5000, nil
	}
	t.Cleanup(func() { probeSegmentMedia = prev })
}

func TestSegmentRepairDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 4, 5, 6)
	fake := newFakeSegmentRepair()
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir}); err != nil {
		t.Fatal(err)
	}
	if len(fake.commits) != 0 {
		t.Fatalf("a dry run committed %v", fake.commits)
	}
	for _, want := range []string{"Segments to add (2)", "a_1_5.ts  2026", "Gaps filled (1)", "finalized again from its stored segments, 2 of them restored", "Dry run: nothing was changed"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestSegmentRepairAppliesOnceAndRefusesMisfits(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	fake := newFakeSegmentRepair()
	prev := uploadSegment
	var uploaded []string
	uploadSegment = func(_ context.Context, path, _ string) error {
		uploaded = append(uploaded, filepath.Base(path))
		return nil
	}
	t.Cleanup(func() { uploadSegment = prev })
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(fake.commits) != 1 || len(fake.commits[0].GetSegments()) != 2 || len(uploaded) != 2 {
		t.Fatalf("commits %v uploads %v", fake.commits, uploaded)
	}
	if s := fake.commits[0].GetSegments()[0]; s.GetSegmentName() != segName(5) || s.GetMediaStartMs() != fake.t0+24000 || s.GetDurationMs() != 6000 {
		t.Fatalf("first placement %v", s)
	}
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(fake.commits) != 1 || !strings.Contains(out.String(), "Nothing to repair") {
		t.Fatalf("a second run did not find nothing to repair:\n%s", out.String())
	}

	// A copy timed 2 s off its gap is refused with the reason.
	other := t.TempDir()
	stubSegmentMedia(t, other, 5)
	probeSegmentMedia = func(context.Context, string) (int64, int64, error) { return 0, 10000, nil }
	misfit := newFakeSegmentRepair()
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, misfit, segmentRepairOptions{Folder: other, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(misfit.commits) != 0 || !strings.Contains(out.String(), "Refused (1):") {
		t.Fatalf("misfit was not refused:\n%s", out.String())
	}
}

func TestSegmentRepairRebuildsAReclaimedChapter(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	fake := newFakeSegmentRepair()
	fake.reclaim = true
	prevUpload, prevPublished, prevSplice := uploadSegment, probePublishedMedia, spliceChapter
	uploadSegment = func(context.Context, string, string) error { return nil }
	probePublishedMedia = func(context.Context, string) ([]assetRestoreTrack, []mediaSpan, error) {
		if len(fake.settled) > 0 {
			return nil, []mediaSpan{{0, 48000}}, nil
		}
		return nil, []mediaSpan{{0, 24000}, {36000, 48000}}, nil
	}
	var spliced []chapterSplice
	spliceChapter = func(_ context.Context, dir, _ string, _ []mediaSpan, s chapterSplice) (string, error) {
		spliced = append(spliced, s)
		return filepath.Join(dir, "spliced.mkv"), nil
	}
	t.Cleanup(func() { uploadSegment, probePublishedMedia, spliceChapter = prevUpload, prevPublished, prevSplice })
	var published []string
	opts := segmentRepairOptions{Folder: dir, PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
		return "http://share.invalid/c1", nil
	},
		Publish: func(_ context.Context, c *foghornpb.DVRSegmentRepairChapter, _ string, _ []assetRestoreTrack) error {
			published = append(published, c.GetChapterId())
			return nil
		}}
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "media 36.000 s -> 48.000 s, holes 1 -> 0") || len(published) != 0 {
		t.Fatalf("dry run of a reclaimed chapter:\n%s", out.String())
	}
	opts.Apply = true
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || len(fake.settled) != 1 || len(fake.settled[0].GetSegmentNames()) != 2 || fake.settled[0].GetRemainingGaps() != 0 {
		t.Fatalf("published %v settled %v\n%s", published, fake.settled, out.String())
	}
	if len(spliced) != 1 || spliced[0].Filled[0].Source != "http://stored.invalid/a_1_5.ts" {
		t.Fatalf("splice did not read the stored rows: %+v", spliced)
	}
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || !strings.Contains(out.String(), "Nothing to repair") {
		t.Fatalf("second run:\n%s", out.String())
	}
}
