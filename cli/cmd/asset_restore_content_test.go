package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// segmentPictures is recorded segment n's key frames, one every 2 s of its
// 6 s, on a timeline starting at base: each picture is the segment's own.
func segmentPictures(n int, base int64) []keyframe {
	return []keyframe{
		{base, fmt.Sprintf("seg%d-0", n)}, {base + 2000, fmt.Sprintf("seg%d-1", n)}, {base + 4000, fmt.Sprintf("seg%d-2", n)},
	}
}

// contentCase is a restored file holding recorded segments from..to (whole,
// 6 s each, from the file's time 0) and a chapter whose ledger rows are the
// given segments, all with a stored copy. A stored copy's own timeline
// starts at 90 s, unlike the file's and the ledger's.
type contentCase struct {
	rows     []*foghornpb.DVRSegmentRepairRow
	file     []keyframe
	fileEnd  int64
	segments map[string][]keyframe
	// failing answers reading a stored copy with an error.
	failing map[string]error
}

func newContentCase(ledgerSegments, fileFrom, fileTo int) *contentCase {
	c := &contentCase{segments: map[string][]keyframe{}}
	for i, row := range chapterLedgerRows(ledgerSegments) {
		row.DownloadUrl = fmt.Sprintf("https://storage.test/%d.ts", i)
		c.rows = append(c.rows, row)
		c.segments[row.DownloadUrl] = segmentPictures(i, 90000)
	}
	for n := fileFrom; n <= fileTo; n++ {
		c.file = append(c.file, segmentPictures(n, int64(n-fileFrom)*6000)...)
	}
	c.fileEnd = int64(fileTo-fileFrom+1) * 6000
	return c
}

func (c *contentCase) record(t *testing.T) (*fakeCoverageClient, string) {
	t.Helper()
	fake, out, err := c.recordErr(t)
	if err != nil {
		t.Fatal(err)
	}
	return fake, out
}

func (c *contentCase) recordErr(t *testing.T) (*fakeCoverageClient, string, error) {
	t.Helper()
	prevTracks, prevFrames := probeCoverageTracks, probeKeyframes
	probeCoverageTracks = func(context.Context, string) ([][]mediaSpan, error) {
		return [][]mediaSpan{runPackets([]mediaSpan{{0, c.fileEnd}})}, nil
	}
	probeKeyframes = func(_ context.Context, source string) ([]keyframe, error) {
		if source == "/backup.mkv" {
			return c.file, nil
		}
		if err := c.failing[source]; err != nil {
			return nil, err
		}
		frames, ok := c.segments[source]
		if !ok {
			return nil, fmt.Errorf("no such object %s", source)
		}
		return frames, nil
	}
	t.Cleanup(func() { probeCoverageTracks, probeKeyframes = prevTracks, prevFrames })
	fake := &fakeCoverageClient{}
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", ActualMediaStartMs: 50000, Ledger: c.rows}
	var out bytes.Buffer
	err := recordChapterCoverage(context.Background(), &out, fake, "t", "dvr1", chapter, "/backup.mkv", "attempt-1")
	return fake, out.String(), err
}

func onlySettle(t *testing.T, fake *fakeCoverageClient, out string) *foghornpb.SettleDVRSegmentRepairChapterRequest {
	t.Helper()
	if len(fake.settles) != 1 {
		t.Fatalf("%d settles, want 1; output:\n%s", len(fake.settles), out)
	}
	return fake.settles[0]
}

// The ledger has segments 0-7 and never recorded 8-9; the restored file
// lacks the first 12 s and holds 2-9, so its 48 s fit the ledger's 48 s by
// timestamps at the wrong place. The stored copies place it: 2-7 are held,
// 0-1, whose last copies are stored, stay lacking, and the span ends with the
// file's media past the ledger.
func TestCoveragePlacesAFileOnAnIncompleteLedgerByContent(t *testing.T) {
	fake, out := newContentCase(8, 2, 9).record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"2.ts", "3.ts", "4.ts", "5.ts", "6.ts", "7.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v: 0.ts and 1.ts are not in the file", s.GetCoveredSegmentNames(), want)
	}
	if s.GetMediaStartMs() != 62000 || s.GetMediaEndMs() != 110000 {
		t.Fatalf("span [%d,%d), want [62000,110000)", s.GetMediaStartMs(), s.GetMediaEndMs())
	}
}

// A file lacking the chapter's first 12 s of equal segments fits the ledger
// by timestamps at three places; its content places it at one.
func TestCoverageSettlesAPartialFileOfEqualSegments(t *testing.T) {
	fake, out := newContentCase(6, 2, 5).record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"2.ts", "3.ts", "4.ts", "5.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v", s.GetCoveredSegmentNames(), want)
	}
}

// A stored segment whose content is not in the file at its place stays
// lacking, though the file has media there.
func TestCoverageKeepsAStoredSegmentTheFileDoesNotHoldAtItsPlace(t *testing.T) {
	c := newContentCase(6, 0, 5)
	for i := range c.file {
		if strings.HasPrefix(c.file[i].Hash, "seg3-") {
			c.file[i].Hash = "other-" + c.file[i].Hash
		}
	}
	fake, out := c.record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"0.ts", "1.ts", "2.ts", "4.ts", "5.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v without 3.ts", s.GetCoveredSegmentNames(), want)
	}
}

// A file with media past the ledger's last row is placed by content; its
// span ends where its media ends.
func TestCoverageRecordsAFileWithMediaBeyondTheLedger(t *testing.T) {
	fake, out := newContentCase(4, 0, 5).record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"0.ts", "1.ts", "2.ts", "3.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v", s.GetCoveredSegmentNames(), want)
	}
	if s.GetMediaStartMs() != 50000 || s.GetMediaEndMs() != 86000 {
		t.Fatalf("span [%d,%d), want [50000,86000)", s.GetMediaStartMs(), s.GetMediaEndMs())
	}
}

// Two stored segments placing the file at different places mean its
// timeline jumps: nothing is recorded, and the output names them.
func TestCoverageRecordsNothingWhenStoredSegmentsDisagree(t *testing.T) {
	c := newContentCase(6, 0, 5)
	// Segment 4's pictures sit 12 s early in the file, where 2's belong.
	for i := range c.file {
		switch {
		case strings.HasPrefix(c.file[i].Hash, "seg4-"):
			c.file[i].Hash = "seg2-" + strings.TrimPrefix(c.file[i].Hash, "seg4-")
		case strings.HasPrefix(c.file[i].Hash, "seg2-"):
			c.file[i].Hash = "seg4-" + strings.TrimPrefix(c.file[i].Hash, "seg2-")
		}
	}
	fake, out := c.record(t)
	if len(fake.settles) != 0 {
		t.Fatalf("recorded %v for a file whose stored segments disagree on its place", fake.settles[0].GetCoveredSegmentNames())
	}
	if !strings.Contains(out, "at different places") {
		t.Fatalf("output does not say why nothing was recorded:\n%s", out)
	}
}

// With no stored segment's content in the file, nothing is recorded and the
// segments compared are named.
func TestCoverageRecordsNothingWhenNoStoredSegmentMatches(t *testing.T) {
	c := newContentCase(3, 0, 2)
	for i := range c.file {
		c.file[i].Hash = "reencoded-" + c.file[i].Hash
	}
	fake, out := c.record(t)
	if len(fake.settles) != 0 {
		t.Fatalf("recorded %v for a file holding no stored segment's content", fake.settles[0].GetCoveredSegmentNames())
	}
	if !strings.Contains(out, "0.ts, 1.ts, 2.ts") {
		t.Fatalf("output does not name the segments compared:\n%s", out)
	}
}

func TestKeyframesFromFrameMD5(t *testing.T) {
	frames, err := keyframesFromFrameMD5("#format: frame checksums\n#tb 0: 1/90000\n#media_type 0: video\n0,    9180000,    9180000,     3600,   115200, bbb\n0,    9000000,    9000000,     3600,   115200, aaa\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := []keyframe{{100000, "aaa"}, {102000, "bbb"}}; !slices.Equal(frames, want) {
		t.Fatalf("frames %v, want %v", frames, want)
	}
}

// A stored MPEG-TS segment and a Matroska file remuxed from it hash alike by
// ffmpeg, whatever each container's timeline.
func TestProbeKeyframesMatchAcrossContainers(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	segment, file := filepath.Join(dir, "0.ts"), filepath.Join(dir, "restored.mkv")
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=25", "-t", "6", "-c:v", "libx264", "-g", "50", "-bf", "2", "-output_ts_offset", "90", "-f", "mpegts", segment},
		{"-output_ts_offset", "-90", "-i", segment, "-c", "copy", file},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y", "-nostdin"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg cannot build the fixture: %v\n%s", err, out)
		}
	}
	seg, err := probeKeyframes(t.Context(), segment)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := probeKeyframes(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	if len(seg) != 3 || len(restored) != 3 {
		t.Fatalf("key frames %v and %v, want 3 each", seg, restored)
	}
	row := ledgerKeyframes(&foghornpb.DVRSegmentRepairRow{SegmentName: "0.ts", MediaStartMs: 50000, MediaEndMs: 56000}, seg)
	if got := contentOffsets(restored, row); len(got) != 1 || got[0] != 50000-restored[0].PtsMs {
		t.Fatalf("offsets %v, want only %d", got, 50000-restored[0].PtsMs)
	}
}

// A row may still name a stored copy whose object is gone. Storage's 404 for
// it means no copy to compare: that row is not named and the output says so,
// while the other rows are placed and named.
func TestCoverageGoesOnWithoutACopyStorageHasNoObjectFor(t *testing.T) {
	c := newContentCase(6, 0, 5)
	c.failing = map[string]error{"https://storage.test/2.ts": errNoStoredObject}
	fake, out := c.record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"0.ts", "1.ts", "3.ts", "4.ts", "5.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v without 2.ts", s.GetCoveredSegmentNames(), want)
	}
	if !strings.Contains(out, "storage has no object for the stored copies of 2.ts") {
		t.Fatalf("output does not name the row without an object:\n%s", out)
	}
}

// Any other failure to read a stored copy, such as a refusal or a timeout,
// records nothing.
func TestCoverageRecordsNothingWhenAStoredCopyCannotBeRead(t *testing.T) {
	for _, readErr := range []error{
		errors.New("read https://storage.test/2.ts: storage answered 403 Forbidden"),
		context.DeadlineExceeded,
	} {
		c := newContentCase(6, 0, 5)
		c.failing = map[string]error{"https://storage.test/2.ts": readErr}
		fake, _, err := c.recordErr(t)
		if err == nil || len(fake.settles) != 0 {
			t.Fatalf("%v: err %v with %d settles, want the error and nothing recorded", readErr, err, len(fake.settles))
		}
	}
}

// Only storage's 404 means a copy has no object.
func TestStoredObjectExistsTellsA404FromOtherAnswers(t *testing.T) {
	for _, c := range []struct {
		status int
		want   func(error) bool
	}{
		{http.StatusPartialContent, func(err error) bool { return err == nil }},
		{http.StatusOK, func(err error) bool { return err == nil }},
		{http.StatusNotFound, func(err error) bool { return errors.Is(err, errNoStoredObject) }},
		{http.StatusForbidden, func(err error) bool { return err != nil && !errors.Is(err, errNoStoredObject) }},
		{http.StatusInternalServerError, func(err error) bool { return err != nil && !errors.Is(err, errNoStoredObject) }},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "bytes=0-0" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(c.status)
		}))
		err := storedObjectExists(t.Context(), srv.URL+"/k/0.ts")
		srv.Close()
		if !c.want(err) {
			t.Errorf("status %d: err %v", c.status, err)
		}
	}
}

// When storage has no object for any of a chapter's stored copies, nothing
// deletable is left: the file is placed by its timestamps, as in a chapter
// without stored copies, and the rows without an object stay lacking.
func TestCoveragePlacesByTimestampsWhenNoStoredCopyHasAnObject(t *testing.T) {
	c := newContentCase(4, 0, 3)
	// 2.ts and 3.ts have no stored copy; 0.ts and 1.ts name copies that are gone.
	c.rows[2].DownloadUrl, c.rows[3].DownloadUrl = "", ""
	c.failing = map[string]error{"https://storage.test/0.ts": errNoStoredObject, "https://storage.test/1.ts": errNoStoredObject}
	fake, out := c.record(t)
	s := onlySettle(t, fake, out)
	if want := []string{"2.ts", "3.ts"}; !slices.Equal(s.GetCoveredSegmentNames(), want) {
		t.Fatalf("covered %v, want %v: 0.ts and 1.ts have no object", s.GetCoveredSegmentNames(), want)
	}
	if s.GetMediaStartMs() != 50000 || s.GetMediaEndMs() != 74000 {
		t.Fatalf("span [%d,%d), want [50000,74000)", s.GetMediaStartMs(), s.GetMediaEndMs())
	}
}

// A rebuild settles the segments it spliced in and names the other rows the
// published file it was built from holds. That file was built without the
// spliced segments, so their stored copies, here the chapter's only ones, are
// never compared with it: the file is placed by its timestamps among the
// other rows, which have no stored copy.
func TestPublishedCoveredLeavesTheSplicedSegmentsOutOfTheComparison(t *testing.T) {
	rows := chapterLedgerRows(6)
	rows[3].DownloadUrl = "https://storage.test/3.ts"
	prevTracks, prevFrames := probeCoverageTracks, probeKeyframes
	probeCoverageTracks = func(context.Context, string) ([][]mediaSpan, error) {
		return [][]mediaSpan{runPackets([]mediaSpan{{0, 18000}, {24000, 36000}})}, nil
	}
	probeKeyframes = func(_ context.Context, source string) ([]keyframe, error) {
		if source == "/published.mkv" {
			var file []keyframe
			for _, n := range []int{0, 1, 2, 4, 5} {
				file = append(file, segmentPictures(n, int64(n)*6000)...)
			}
			return file, nil
		}
		if source == rows[3].DownloadUrl {
			return segmentPictures(3, 90000), nil
		}
		return nil, fmt.Errorf("no such object %s", source)
	}
	t.Cleanup(func() { probeCoverageTracks, probeKeyframes = prevTracks, prevFrames })
	chapter := &foghornpb.DVRSegmentRepairChapter{ChapterId: "c1", ActualMediaStartMs: 50000, Ledger: rows}
	var out bytes.Buffer
	covered, err := publishedCovered(t.Context(), &out, chapterRebuild{Published: "/published.mkv"}, chapter, []string{"3.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"0.ts", "1.ts", "2.ts", "4.ts", "5.ts"}; !slices.Equal(covered, want) {
		t.Fatalf("covered %v, want %v; output:\n%s", covered, want, out.String())
	}
}

// A probe that fails says why in ffprobe's own words, with the URL's
// signature left out.
func TestProbeFailureCarriesFFprobeReasonWithoutTheSignature(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	_, _, _, err := probeMainMedia(t.Context(), srv.URL+"/vod/a.mkv.att-1?X-Amz-Signature=secret")
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err %v, want ffprobe's 403 without the signature", err)
	}
}

// No error shows a presigned URL's signature: not a failed PUT of a segment
// copy, not a failed GET of a stored copy, and not ffmpeg's or ffprobe's own
// output, which echoes the URLs it read.
func TestErrorsAndToolOutputCarryNoURLSignature(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	signed := srv.URL + "/seg.ts?X-Amz-Credential=key&X-Amz-Signature=secret"
	srv.Close()
	copyPath := filepath.Join(t.TempDir(), "seg.ts")
	if err := os.WriteFile(copyPath, []byte("ts"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := uploadSegmentCopy(t.Context(), copyPath, signed)
	get := storedObjectExists(t.Context(), signed)
	tool := toolFailure(errors.New("exit status 1"), []byte("[in#0] Error opening input "+signed+": Connection refused\nhttps://b.test/x.ts?X-Amz-Signature=secret2 failed"))
	for name, err := range map[string]error{"PUT": put, "GET": get, "ffmpeg output": tool} {
		if err == nil || strings.Contains(err.Error(), "Signature") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: %v, want an error without the signature", name, err)
		}
		if !strings.Contains(err.Error(), "seg.ts") {
			t.Fatalf("%s: %v, want the URL without its query", name, err)
		}
	}
}
