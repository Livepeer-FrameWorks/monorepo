package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// settleWorld is a recording of one chapter c1 whose ledger rows 0.ts-5.ts
// last 6 s each from 50 s. Its published media covers every row's time, but
// at the time of 4.ts it holds other pictures than 4.ts's stored copy.
type settleWorld struct {
	copies   map[string]bool // rows with a stored copy
	repaired map[string]bool
	lacking  map[string]bool // stored rows the published media lacks by the ledger
	lost     map[string]bool // lost_local rows
	pending  map[string]bool // rows whose segment has not reached storage yet
	// arrive names a pending row whose segment reaches storage right after a
	// plan is read.
	arrive     string
	runs       []mediaSpan // the published media's runs, on its own timeline from 0
	restore    string      // unsettled restore that published the media
	unrecorded string      // restore that replaced the media with no provenance
	settles    []*foghornpb.SettleDVRSegmentRepairChapterRequest
}

func newSettleWorld() *settleWorld {
	return &settleWorld{copies: map[string]bool{}, repaired: map[string]bool{}, lacking: map[string]bool{}, lost: map[string]bool{}, pending: map[string]bool{},
		runs: []mediaSpan{{0, 36000}}}
}

func settleRow(i int) string { return fmt.Sprintf("%d.ts", i) }

func (w *settleWorld) chapter() *foghornpb.DVRSegmentRepairChapter {
	c := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", PlaybackArtifactHash: "p1", State: "reclaimed", RebuiltFromPublished: true,
		StartMs: 50000, EndMs: 86000, ActualMediaStartMs: 50000, RestoreAttemptId: w.restore, UnrecordedRestoreAttemptId: w.unrecorded}
	for i := range 6 {
		name := settleRow(i)
		row := &foghornpb.DVRSegmentRepairRow{SegmentName: name, MediaStartMs: 50000 + int64(i)*6000, MediaEndMs: 56000 + int64(i)*6000, Repaired: w.repaired[name]}
		if w.copies[name] {
			row.DownloadUrl = "http://stored.invalid/" + name
		} else {
			row.Reclaimed = !w.lost[name] && !w.pending[name]
		}
		c.Ledger = append(c.Ledger, row)
		if w.copies[name] && w.lacking[name] {
			c.Lacking = append(c.Lacking, row)
		}
	}
	return c
}

func (w *settleWorld) PlanDVRSegmentRepair(_ context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	resp := &foghornpb.PlanDVRSegmentRepairResponse{LedgerRows: 6, Chapters: []*foghornpb.DVRSegmentRepairChapter{w.chapter()}}
	if w.arrive != "" {
		delete(w.pending, w.arrive)
		w.copies[w.arrive] = true
	}
	for _, f := range req.GetFiles() {
		name := f.GetSegmentName()
		if !w.lost[name] {
			resp.InLedger = append(resp.InLedger, name)
			continue
		}
		i := int64(name[0] - '0')
		resp.Candidates = append(resp.Candidates, &foghornpb.DVRSegmentRepairCandidate{SegmentName: name, SizeBytes: f.GetSizeBytes(), UploadUrl: "http://upload.invalid/" + name,
			LostRow: &foghornpb.DVRSegmentRepairLostRow{MediaStartMs: 50000 + i*6000, MediaEndMs: 56000 + i*6000, DurationMs: 6000}})
	}
	return resp, nil
}

func (w *settleWorld) CommitDVRSegmentRepair(_ context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	resp := &foghornpb.CommitDVRSegmentRepairResponse{RepairId: "r1", SpliceChapterIds: []string{"c1"}}
	for _, s := range req.GetSegments() {
		name := s.GetSegmentName()
		delete(w.lost, name)
		w.copies[name], w.repaired[name], w.lacking[name] = true, true, true
		resp.Restored = append(resp.Restored, name)
	}
	return resp, nil
}

func (w *settleWorld) SettleDVRSegmentRepairChapter(_ context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	w.settles = append(w.settles, req)
	return &foghornpb.SettleDVRSegmentRepairChapterResponse{}, nil
}

// stub answers every probe: a stored copy of row i holds row i's pictures;
// the published media and a restored file hold them at their row's place,
// except 4.ts's; a rebuilt file holds them for every row, 4.ts's excepted.
func (w *settleWorld) stub(t *testing.T) {
	t.Helper()
	stubSegmentLead(t)
	filePictures := func(runs []mediaSpan) []keyframe {
		var frames []keyframe
		for i := range 6 {
			start := int64(i) * 6000
			if !slices.ContainsFunc(runs, func(r mediaSpan) bool { return r.StartMs <= start && r.EndMs >= start+6000 }) {
				continue
			}
			if i == 4 {
				frames = append(frames, keyframe{start, "other-0"}, keyframe{start + 2000, "other-1"}, keyframe{start + 4000, "other-2"})
				continue
			}
			frames = append(frames, segmentPictures(i, start)...)
		}
		return frames
	}
	runsOf := func(source string) []mediaSpan {
		if strings.HasSuffix(source, "spliced.mkv") {
			return []mediaSpan{{0, 36000}}
		}
		return w.runs
	}
	prevPublished, prevSplice, prevTracks, prevFrames, prevSegment, prevUpload := probePublishedMedia, spliceChapter, probeCoverageTracks, probeKeyframes, probeSegmentMedia, uploadSegment
	probePublishedMedia = func(_ context.Context, source string) ([]assetRestoreTrack, []mediaSpan, error) {
		return nil, runsOf(source), nil
	}
	spliceChapter = func(_ context.Context, dir, _ string, _ []mediaSpan, _ chapterSplice) (string, error) {
		return filepath.Join(dir, "spliced.mkv"), nil
	}
	probeCoverageTracks = func(_ context.Context, source string) ([][]mediaSpan, error) {
		return [][]mediaSpan{runPackets(runsOf(source))}, nil
	}
	probeKeyframes = func(_ context.Context, source string) ([]keyframe, error) {
		if name, ok := strings.CutPrefix(source, "http://stored.invalid/"); ok {
			return segmentPictures(int(name[0]-'0'), 90000), nil
		}
		return filePictures(runsOf(source)), nil
	}
	probeSegmentMedia = func(context.Context, string) (int64, int64, error) { return 0, 6000, nil }
	uploadSegment = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() {
		probePublishedMedia, spliceChapter, probeCoverageTracks, probeKeyframes, probeSegmentMedia, uploadSegment = prevPublished, prevSplice, prevTracks, prevFrames, prevSegment, prevUpload
	})
}

func (w *settleWorld) repair(t *testing.T, folder string) string {
	t.Helper()
	opts := segmentRepairOptions{Apply: true, Folder: folder, TenantID: "t", DVRHash: "dvr1",
		PublishedURL: func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error) {
			return "http://share.invalid/c1", nil
		},
		Publish: func(context.Context, *foghornpb.DVRSegmentRepairChapter, string, []assetRestoreTrack) (string, error) {
			return "attempt-rebuild", nil
		}}
	var out bytes.Buffer
	if err := runSegmentRepair(t.Context(), &out, w, opts); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return out.String()
}

// Every caller of SettleDVRSegmentRepairChapter names a row with a stored copy
// only when that copy's content is in the media published now: 4.ts, whose
// time the published media covers with other pictures, is never named, by the
// pending settle, the record of an unrecorded restore, a rebuild or a plain
// restore, also when its copy was restored in the same run, and not while it
// is pending, also when its segment arrives between the plan and the settle.
func TestNoSettleNamesAStoredRowThePublishedMediaLacks(t *testing.T) {
	cases := map[string]func(t *testing.T, w *settleWorld) string{
		"pending settle of a repair whose wait ended": func(t *testing.T, w *settleWorld) string {
			w.restore = "attempt-0"
			for _, name := range []string{"3.ts", "4.ts"} {
				w.copies[name], w.repaired[name], w.lacking[name] = true, true, true
			}
			return w.repair(t, "")
		},
		"record of an unrecorded restore, with 4.ts restored from a copy in the run": func(t *testing.T, w *settleWorld) string {
			w.unrecorded = "attempt-u"
			w.lost["4.ts"] = true
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "4.ts"), []byte("ts"), 0o600); err != nil {
				t.Fatal(err)
			}
			return w.repair(t, dir)
		},
		"pending settle, with 4.ts restored from a copy in the run": func(t *testing.T, w *settleWorld) string {
			w.restore = "attempt-0"
			w.copies["3.ts"], w.repaired["3.ts"], w.lacking["3.ts"] = true, true, true
			w.lost["4.ts"] = true
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "4.ts"), []byte("ts"), 0o600); err != nil {
				t.Fatal(err)
			}
			return w.repair(t, dir)
		},
		"rebuild": func(t *testing.T, w *settleWorld) string {
			w.runs = []mediaSpan{{0, 12000}, {18000, 36000}}
			w.copies["2.ts"], w.repaired["2.ts"], w.lacking["2.ts"] = true, true, true
			w.copies["4.ts"] = true
			return w.repair(t, "")
		},
		"plain restore, with 4.ts pending": func(t *testing.T, w *settleWorld) string {
			w.unrecorded = "attempt-u"
			w.copies["3.ts"], w.pending["4.ts"] = true, true
			var out bytes.Buffer
			identity := &commodorepb.AdminResolveAssetResponse{TenantId: "t", DvrHash: "dvr1", ArtifactHash: "p1"}
			if err := recordRestoredChapterCoverage(t.Context(), &out, w, identity, "/restored.mkv", "attempt-u"); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			return out.String()
		},
		"pending settle, with 4.ts arriving between plan and settle": func(t *testing.T, w *settleWorld) string {
			w.restore = "attempt-0"
			w.copies["3.ts"], w.repaired["3.ts"], w.lacking["3.ts"] = true, true, true
			w.pending["4.ts"], w.arrive = true, "4.ts"
			return w.repair(t, "")
		},
		"plain restore": func(t *testing.T, w *settleWorld) string {
			w.unrecorded = "attempt-u"
			w.copies["3.ts"], w.copies["4.ts"] = true, true
			var out bytes.Buffer
			identity := &commodorepb.AdminResolveAssetResponse{TenantId: "t", DvrHash: "dvr1", ArtifactHash: "p1"}
			if err := recordRestoredChapterCoverage(t.Context(), &out, w, identity, "/restored.mkv", "attempt-u"); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			return out.String()
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			w := newSettleWorld()
			w.stub(t)
			out := run(t, w)
			for _, s := range w.settles {
				if slices.Contains(s.GetSegmentNames(), "4.ts") || slices.Contains(s.GetCoveredSegmentNames(), "4.ts") {
					t.Fatalf("settle names 4.ts: segments %v covered %v\n%s", s.GetSegmentNames(), s.GetCoveredSegmentNames(), out)
				}
			}
			if !strings.Contains(out, "4.ts") {
				t.Fatalf("the output does not name 4.ts as unsettled:\n%s", out)
			}
		})
	}
}
