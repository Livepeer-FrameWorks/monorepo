package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// lost names ledger rows that hold timing but no media (lost_local).
	lost map[string]bool
	// edge names the files the recording's node holds, for from_edge.
	edge []int64
	// takeNone makes a commit queue no chapter and list none for a splice.
	takeNone bool
	// restoreAttempt is the unsettled restore that published the chapter.
	restoreAttempt string
	// splitAt, when set, splits the recording into finalized chapters c1
	// before it and c2 from it.
	splitAt int64
}

func newFakeSegmentRepair() *fakeSegmentRepair {
	f := &fakeSegmentRepair{t0: 1_796_000_000_000, ledger: map[string][2]int64{}, settledN: map[string]bool{}, lost: map[string]bool{}}
	for _, n := range []int64{1, 2, 3, 4, 7, 8} {
		f.ledger[segName(n)] = [2]int64{f.t0 + (n-1)*6000, f.t0 + n*6000}
	}
	return f
}

func segName(n int64) string { return "a_1_" + string(rune('0'+n)) + ".ts" }

func (f *fakeSegmentRepair) PlanDVRSegmentRepair(_ context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	resp := &foghornpb.PlanDVRSegmentRepairResponse{LedgerRows: int64(len(f.ledger))}
	for name := range f.lost {
		resp.LostRows++
		resp.LostMs += f.ledger[name][1] - f.ledger[name][0]
	}
	files := req.GetFiles()
	if req.GetFromEdge() {
		resp.EdgeNodeId = "node-1"
		files = nil
		for _, n := range f.edge {
			files = append(files, &foghornpb.DVRSegmentRepairFile{SegmentName: segName(n), SizeBytes: 2})
		}
	}
	for _, file := range files {
		name := file.GetSegmentName()
		c := &foghornpb.DVRSegmentRepairCandidate{SegmentName: name, SizeBytes: file.GetSizeBytes(), UploadUrl: "http://upload.invalid/" + name}
		if req.GetFromEdge() {
			c.UploadUrl, c.Stored, c.DownloadUrl = "", true, "http://stored.invalid/"+name
		}
		if span, ok := f.ledger[name]; ok {
			if !f.lost[name] {
				resp.InLedger = append(resp.InLedger, name)
				continue
			}
			c.LostRow = &foghornpb.DVRSegmentRepairLostRow{MediaStartMs: span[0], MediaEndMs: span[1], DurationMs: span[1] - span[0]}
		}
		resp.Candidates = append(resp.Candidates, c)
	}
	_, has5 := f.ledger[segName(5)]
	if !has5 {
		resp.Gaps = []*foghornpb.DVRLedgerGap{{StartMs: f.t0 + 24000, EndMs: f.t0 + 36000, Before: segName(4), After: segName(7)}}
	}
	// a_1_4's stored media ties the media timeline to the wall clock.
	resp.Anchors = []*foghornpb.DVRSegmentRepairAnchor{{SegmentName: segName(4), MediaStartMs: f.t0 + 18000, DownloadUrl: "http://stored.invalid/" + segName(4)}}
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", PlaybackArtifactHash: "p1", StartMs: f.t0, EndMs: f.t0 + 48000, ActualMediaStartMs: f.t0, State: "finalized"}
	if f.reclaim {
		chapter.State, chapter.RebuiltFromPublished = "reclaimed", true
		chapter.LedgerShortfall = "8 segments its published media holds are no longer in storage"
		chapter.RestoreAttemptId = f.restoreAttempt
		for _, n := range []int64{5, 6} {
			if span, ok := f.ledger[segName(n)]; ok && !f.settledN[segName(n)] {
				chapter.Lacking = append(chapter.Lacking, &foghornpb.DVRSegmentRepairRow{SegmentName: segName(n), MediaStartMs: span[0], MediaEndMs: span[1], DownloadUrl: "http://stored.invalid/" + segName(n), Repaired: true})
			}
		}
		// The ledger rows of the chapter: only the unsettled repaired rows
		// still have a stored copy.
		for n := int64(1); n <= 8; n++ {
			span, ok := f.ledger[segName(n)]
			if !ok {
				continue
			}
			row := &foghornpb.DVRSegmentRepairRow{SegmentName: segName(n), MediaStartMs: span[0], MediaEndMs: span[1], Reclaimed: !f.lost[segName(n)]}
			if (n == 5 || n == 6) && !f.settledN[segName(n)] {
				row.DownloadUrl, row.Repaired, row.Reclaimed = "http://stored.invalid/"+segName(n), true, false
			}
			chapter.Ledger = append(chapter.Ledger, row)
		}
	}
	resp.Chapters = []*foghornpb.DVRSegmentRepairChapter{chapter}
	if f.splitAt > 0 {
		chapter.EndMs = f.t0 + f.splitAt
		resp.Chapters = append(resp.Chapters, &foghornpb.DVRSegmentRepairChapter{
			ChapterId: "c2", PlaybackArtifactHash: "p2", StartMs: f.t0 + f.splitAt, EndMs: f.t0 + 48000, State: "finalized",
		})
	}
	return resp, nil
}

func (f *fakeSegmentRepair) CommitDVRSegmentRepair(_ context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	f.commits = append(f.commits, req)
	resp := &foghornpb.CommitDVRSegmentRepairResponse{RepairId: "r1"}
	for _, s := range req.GetSegments() {
		if f.lost[s.GetSegmentName()] {
			delete(f.lost, s.GetSegmentName())
			resp.Restored = append(resp.Restored, s.GetSegmentName())
			continue
		}
		f.ledger[s.GetSegmentName()] = [2]int64{s.GetMediaStartMs(), s.GetMediaEndMs()}
		resp.Inserted = append(resp.Inserted, s.GetSegmentName())
	}
	switch {
	case f.splitAt > 0:
		// Foghorn queues the chapter each segment starts in.
		for _, c := range []struct {
			id         string
			start, end int64
		}{{"c1", f.t0, f.t0 + f.splitAt}, {"c2", f.t0 + f.splitAt, f.t0 + 48000}} {
			for _, seg := range req.GetSegments() {
				if seg.GetMediaStartMs() >= c.start && seg.GetMediaStartMs() < c.end {
					resp.RequeuedChapterIds = append(resp.RequeuedChapterIds, c.id)
					break
				}
			}
		}
	case f.takeNone:
	case f.reclaim:
		resp.SpliceChapterIds = []string{"c1"}
	default:
		resp.RequeuedChapterIds = []string{"c1"}
	}
	return resp, nil
}

func (f *fakeSegmentRepair) SettleDVRSegmentRepairChapter(_ context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	f.settled = append(f.settled, req)
	f.restoreAttempt = ""
	for _, n := range req.GetSegmentNames() {
		f.settledN[n] = true
	}
	return &foghornpb.SettleDVRSegmentRepairChapterResponse{Reclaimed: int64(len(req.GetSegmentNames()))}, nil
}

// stubSegmentMedia gives every copy in dir a media timeline 5 s ahead of the
// wall clock: a_1_N starts at (N-1)*6 s + 5 s.
// stubSegmentLead makes every stub segment's first picture its earliest
// packet.
func stubSegmentLead(t *testing.T) {
	t.Helper()
	prev := probeSegmentPictures
	probeSegmentPictures = func(context.Context, string) (pictureLayout, error) { return pictureLayout{}, nil }
	t.Cleanup(func() { probeSegmentPictures = prev })
}

func stubSegmentMedia(t *testing.T, dir string, names ...int64) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, segName(n)), []byte("ts"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prevCoverage, prevFrames := probeCoverageTracks, probeKeyframes
	// The published media's one main track is its probed video runs; a
	// rebuilt file holds the whole recording.
	fileRuns := func(ctx context.Context, source string) ([]mediaSpan, error) {
		if strings.HasSuffix(source, "spliced.mkv") {
			return []mediaSpan{{0, 48000}}, nil
		}
		_, runs, err := probePublishedMedia(ctx, source)
		return runs, err
	}
	probeCoverageTracks = func(ctx context.Context, source string) ([][]mediaSpan, error) {
		runs, err := fileRuns(ctx, source)
		return [][]mediaSpan{runPackets(runs)}, err
	}
	// A stored copy of a_1_N holds segment N's pictures; a file holds the
	// pictures of every segment its runs hold, at the segment's place.
	probeKeyframes = func(ctx context.Context, source string) ([]keyframe, error) {
		if name, ok := strings.CutPrefix(source, "http://stored.invalid/"); ok {
			return segmentPictures(int(name[4]-'0'), 90000), nil
		}
		runs, err := fileRuns(ctx, source)
		if err != nil {
			return nil, err
		}
		var frames []keyframe
		for n := int64(1); n <= 8; n++ {
			start, end := (n-1)*6000, n*6000
			if slices.ContainsFunc(runs, func(r mediaSpan) bool { return r.StartMs <= start && r.EndMs >= end }) {
				frames = append(frames, segmentPictures(int(n), start)...)
			}
		}
		return frames, nil
	}
	t.Cleanup(func() { probeCoverageTracks, probeKeyframes = prevCoverage, prevFrames })
	stubSegmentLead(t)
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
		Publish: func(_ context.Context, c *foghornpb.DVRSegmentRepairChapter, _ string, _ []assetRestoreTrack) (string, error) {
			published = append(published, c.GetChapterId())
			return "attempt-1", nil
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
	if len(published) != 1 || len(fake.settled) != 1 || len(fake.settled[0].GetSegmentNames()) != 2 || fake.settled[0].GetRemainingGaps() != 0 ||
		fake.settled[0].GetRestoreAttemptId() != "attempt-1" {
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

// A copy of a lost_local row's segment restores the row at the row's own
// timing, from a folder and from the recording's node; a copy whose media
// lasts other than the row is refused with the reason; a lost row without a
// copy is reported and leaves nothing to repair.
func TestSegmentRepairRestoresLostRows(t *testing.T) {
	prevUpload := uploadSegment
	uploadSegment = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() { uploadSegment = prevUpload })
	for _, fromEdge := range []bool{false, true} {
		dir := t.TempDir()
		stubSegmentMedia(t, dir, 3)
		fake := newFakeSegmentRepair()
		fake.lost[segName(3)], fake.lost[segName(2)] = true, true
		fake.edge = []int64{3}
		opts := segmentRepairOptions{Folder: dir, FromEdge: fromEdge}
		var out bytes.Buffer
		if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"2 rows without media (lost) totalling 12.000 s", "a_1_3.ts", "on its lost row", "Dry run"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("from_edge=%v: dry run lacks %q:\n%s", fromEdge, want, out.String())
			}
		}
		opts.Apply = true
		out.Reset()
		if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
			t.Fatal(err)
		}
		if len(fake.commits) != 1 || len(fake.commits[0].GetSegments()) != 1 {
			t.Fatalf("from_edge=%v: commits %v", fromEdge, fake.commits)
		}
		if p := fake.commits[0].GetSegments()[0]; p.GetSegmentName() != segName(3) || p.GetMediaStartMs() != fake.t0+12000 ||
			p.GetMediaEndMs() != fake.t0+18000 || p.GetDurationMs() != 6000 {
			t.Fatalf("from_edge=%v: placement %v, want the lost row's own timing", fromEdge, p)
		}
		if !strings.Contains(out.String(), "restored the media of 1 lost rows") {
			t.Fatalf("from_edge=%v: apply output:\n%s", fromEdge, out.String())
		}
		out.Reset()
		if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
			t.Fatal(err)
		}
		if len(fake.commits) != 1 || !strings.Contains(out.String(), "Nothing to repair") || !strings.Contains(out.String(), "1 rows without media (lost)") {
			t.Fatalf("from_edge=%v: second run:\n%s", fromEdge, out.String())
		}
	}

	dir := t.TempDir()
	stubSegmentMedia(t, dir, 3)
	probeSegmentMedia = func(context.Context, string) (int64, int64, error) { return 0, 4000, nil }
	fake := newFakeSegmentRepair()
	fake.lost[segName(3)] = true
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(fake.commits) != 0 || !strings.Contains(out.String(), "a_1_3.ts: its media lasts 4.000 s, its lost ledger row") {
		t.Fatalf("a copy shorter than its lost row was not refused:\n%s", out.String())
	}
}

// A copy named as a lost row's segment that lasts as long as the row but
// whose media lands elsewhere on the anchored timeline is another segment: it
// is refused with the reason and never stored.
func TestSegmentRepairRefusesALostRowCopyOffTheAnchoredTimeline(t *testing.T) {
	prevUpload := uploadSegment
	var uploads []string
	uploadSegment = func(_ context.Context, path, _ string) error {
		uploads = append(uploads, path)
		return nil
	}
	t.Cleanup(func() { uploadSegment = prevUpload })
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 3)
	anchored := probeSegmentMedia
	probeSegmentMedia = func(ctx context.Context, source string) (int64, int64, error) {
		if filepath.Base(source) == segName(3) && !strings.HasPrefix(source, "http") {
			return 29000, 35000, nil // a_1_5's media under a_1_3's name
		}
		return anchored(ctx, source)
	}
	fake := newFakeSegmentRepair()
	fake.lost[segName(3)] = true
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(fake.commits) != 0 || len(uploads) != 0 || !strings.Contains(out.String(), "a_1_3.ts: its media lands at") {
		t.Fatalf("commits %v uploads %v: a copy off the anchored timeline was not refused:\n%s", fake.commits, uploads, out.String())
	}
}

// A commit that stores segments in a published chapter's range but neither
// queues that chapter nor lists it for a splice fails the repair, naming the
// chapter, instead of reporting it rebuilt.
func TestSegmentRepairFailsWhenNoChapterTakesTheSegments(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	prev := uploadSegment
	uploadSegment = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() { uploadSegment = prev })
	fake := newFakeSegmentRepair()
	fake.takeNone = true
	var out bytes.Buffer
	err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true})
	if err == nil || !strings.Contains(err.Error(), "chapters c1 were neither queued for finalization nor listed for a splice") {
		t.Fatalf("err = %v, want the untaken chapter named\n%s", err, out.String())
	}
}

// A chapter whose published media the ledger cannot supply and already holds
// the placed segments is never shown as finalized again from them.
func TestSegmentRepairDryRunNeverCallsASpliceAFinalize(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	prevPublished := probePublishedMedia
	probePublishedMedia = func(context.Context, string) ([]assetRestoreTrack, []mediaSpan, error) {
		return nil, []mediaSpan{{0, 48000}}, nil
	}
	t.Cleanup(func() { probePublishedMedia = prevPublished })
	fake := newFakeSegmentRepair()
	fake.reclaim = true
	var out bytes.Buffer
	opts := segmentRepairOptions{Folder: dir, PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
		return "http://share.invalid/c1", nil
	}}
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "finalized again") {
		t.Fatalf("a chapter rebuilt from its published media was reported finalized again:\n%s", out.String())
	}
}

// A repair whose restore was published but whose wait ended before the
// settle is finished by the next run: the published media holds the repaired
// segments, so it settles them with that restore; the run after that finds
// nothing to repair.
func TestSegmentRepairRerunSettlesAPublishedSplice(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	fake := newFakeSegmentRepair()
	fake.reclaim = true
	prevUpload, prevPublished, prevSplice := uploadSegment, probePublishedMedia, spliceChapter
	uploadSegment = func(context.Context, string, string) error { return nil }
	probePublishedMedia = func(context.Context, string) ([]assetRestoreTrack, []mediaSpan, error) {
		if fake.restoreAttempt != "" || len(fake.settled) > 0 {
			return nil, []mediaSpan{{0, 48000}}, nil
		}
		return nil, []mediaSpan{{0, 24000}, {36000, 48000}}, nil
	}
	spliceChapter = func(_ context.Context, dir, _ string, _ []mediaSpan, _ chapterSplice) (string, error) {
		return filepath.Join(dir, "spliced.mkv"), nil
	}
	t.Cleanup(func() { uploadSegment, probePublishedMedia, spliceChapter = prevUpload, prevPublished, prevSplice })
	opts := segmentRepairOptions{Folder: dir, Apply: true, PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
		return "http://share.invalid/c1", nil
	},
		Publish: func(context.Context, *foghornpb.DVRSegmentRepairChapter, string, []assetRestoreTrack) (string, error) {
			fake.restoreAttempt = "attempt-1"
			return "attempt-1", fmt.Errorf("the nodes did not describe the repaired media within the wait")
		}}
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err == nil || len(fake.settled) != 0 {
		t.Fatalf("first run: err %v settled %v, want the wait error and no settle", err, fake.settled)
	}
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatalf("rerun: %v\n%s", err, out.String())
	}
	if len(fake.settled) != 1 || fake.settled[0].GetRestoreAttemptId() != "attempt-1" || len(fake.settled[0].GetSegmentNames()) != 2 {
		t.Fatalf("rerun settled %v, want a_1_5 and a_1_6 with attempt-1\n%s", fake.settled, out.String())
	}
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, opts); err != nil {
		t.Fatal(err)
	}
	if len(fake.settled) != 1 || !strings.Contains(out.String(), "Nothing to repair") {
		t.Fatalf("second rerun:\n%s", out.String())
	}
}

// A placed segment belongs to the chapter its media starts in, as in
// Foghorn's ledger: one that starts in c1 and ends in c2 does not make c2 a
// chapter that took no segment, and the dry run counts it for c1 only.
func TestSegmentRepairAssignsASegmentToTheChapterItStartsIn(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	prev := uploadSegment
	uploadSegment = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() { uploadSegment = prev })
	fake := newFakeSegmentRepair()
	fake.splitAt = 33000
	var out bytes.Buffer
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "finalized again from its stored segments, 2 of them restored") || strings.Contains(out.String(), "Chapter c2") {
		t.Fatalf("dry run does not count both segments for c1 only:\n%s", out.String())
	}
	out.Reset()
	if err := runSegmentRepair(context.Background(), &out, fake, segmentRepairOptions{Folder: dir, Apply: true}); err != nil {
		t.Fatalf("apply: %v\n%s", err, out.String())
	}
}

// Publishing the rebuilt media replaces the published object, which the
// staging cleanup then deletes: the rows a rebuild settles are found in the
// rebuilt file, never in the published object after the publish.
func TestRebuildPlacesThePublishedFileBeforeReplacingIt(t *testing.T) {
	stubSegmentLead(t)
	ledger := chapterLedgerRows(4)
	lacking := &foghornpb.DVRSegmentRepairRow{SegmentName: "2.ts", MediaStartMs: ledger[2].GetMediaStartMs(), MediaEndMs: ledger[2].GetMediaEndMs(),
		DownloadUrl: "http://stored.invalid/2.ts", Repaired: true}
	ledger[2] = lacking
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", PlaybackArtifactHash: "p1", State: "reclaimed", RebuiltFromPublished: true,
		StartMs: 50000, EndMs: 74000, ActualMediaStartMs: 50000, Ledger: ledger, Lacking: []*foghornpb.DVRSegmentRepairRow{lacking}}
	published := false
	prevPublished, prevSplice, prevCoverage, prevFrames := probePublishedMedia, spliceChapter, probeCoverageTracks, probeKeyframes
	probePublishedMedia = func(context.Context, string) ([]assetRestoreTrack, []mediaSpan, error) {
		return nil, []mediaSpan{{0, 12000}, {18000, 24000}}, nil
	}
	spliceChapter = func(_ context.Context, dir, _ string, _ []mediaSpan, _ chapterSplice) (string, error) {
		return filepath.Join(dir, "spliced.mkv"), nil
	}
	probeCoverageTracks = func(_ context.Context, source string) ([][]mediaSpan, error) {
		if !strings.HasSuffix(source, "spliced.mkv") {
			return nil, fmt.Errorf("probed %s, not the rebuilt file", source)
		}
		return [][]mediaSpan{runPackets([]mediaSpan{{0, 24000}})}, nil
	}
	probeKeyframes = func(_ context.Context, source string) ([]keyframe, error) {
		switch {
		case source == lacking.GetDownloadUrl():
			return segmentPictures(2, 90000), nil
		case strings.HasSuffix(source, "spliced.mkv"):
			var frames []keyframe
			for n := range 4 {
				frames = append(frames, segmentPictures(n, int64(n)*6000)...)
			}
			return frames, nil
		case published:
			return nil, errors.New("Server returned 404 Not Found")
		}
		return nil, fmt.Errorf("probed %s, not the rebuilt file", source)
	}
	t.Cleanup(func() {
		probePublishedMedia, spliceChapter, probeCoverageTracks, probeKeyframes = prevPublished, prevSplice, prevCoverage, prevFrames
	})
	fake := newFakeSegmentRepair()
	opts := segmentRepairOptions{Apply: true,
		PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
			return "http://share.invalid/c1", nil
		},
		Publish: func(context.Context, *foghornpb.DVRSegmentRepairChapter, string, []assetRestoreTrack) (string, error) {
			published = true
			return "attempt-1", nil
		}}
	var out bytes.Buffer
	if err := rebuildChapter(t.Context(), &out, fake, opts, chapter); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(fake.settled) != 1 || !slices.Equal(fake.settled[0].GetSegmentNames(), []string{"2.ts"}) ||
		!slices.Equal(fake.settled[0].GetCoveredSegmentNames(), []string{"0.ts", "1.ts", "3.ts"}) {
		t.Fatalf("settled %v\n%s", fake.settled, out.String())
	}
}

// A rebuilt file that lacks a filled segment's pictures at its place is never
// published: the customer's published recording is replaced only by a file
// that holds every segment spliced into it.
func TestRebuildRefusesAFileThatLacksAFilledSegment(t *testing.T) {
	dir := t.TempDir()
	stubSegmentMedia(t, dir, 5, 6)
	fake := newFakeSegmentRepair()
	fake.reclaim = true
	prevUpload, prevPublished, prevSplice, filePictures := uploadSegment, probePublishedMedia, spliceChapter, probeKeyframes
	uploadSegment = func(context.Context, string, string) error { return nil }
	probePublishedMedia = func(context.Context, string) ([]assetRestoreTrack, []mediaSpan, error) {
		return nil, []mediaSpan{{0, 24000}, {36000, 48000}}, nil
	}
	spliceChapter = func(_ context.Context, dir, _ string, _ []mediaSpan, _ chapterSplice) (string, error) {
		return filepath.Join(dir, "spliced.mkv"), nil
	}
	// The rebuilt file holds a_1_5 but not a_1_6's pictures.
	probeKeyframes = func(ctx context.Context, source string) ([]keyframe, error) {
		frames, err := filePictures(ctx, source)
		if !strings.HasSuffix(source, "spliced.mkv") {
			return frames, err
		}
		return slices.DeleteFunc(frames, func(k keyframe) bool { return strings.HasPrefix(k.Hash, "seg6-") }), err
	}
	t.Cleanup(func() {
		uploadSegment, probePublishedMedia, spliceChapter, probeKeyframes = prevUpload, prevPublished, prevSplice, filePictures
	})
	var published []string
	opts := segmentRepairOptions{Folder: dir, Apply: true, PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
		return "http://share.invalid/c1", nil
	},
		Publish: func(_ context.Context, c *foghornpb.DVRSegmentRepairChapter, _ string, _ []assetRestoreTrack) (string, error) {
			published = append(published, c.GetChapterId())
			return "attempt-1", nil
		}}
	var out bytes.Buffer
	err := runSegmentRepair(context.Background(), &out, fake, opts)
	if len(published) != 0 || len(fake.settled) != 0 || err == nil || !strings.Contains(err.Error(), "a_1_6.ts") {
		t.Fatalf("published %v settled %v err %v, want no publish and an error naming a_1_6.ts\n%s", published, fake.settled, err, out.String())
	}
}
