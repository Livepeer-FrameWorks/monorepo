package cmd

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// chapterCoverageClient is the part of the Foghorn client that records which
// ledger rows a chapter's published media holds.
type chapterCoverageClient interface {
	SettleDVRSegmentRepairChapter(ctx context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error)
}

// probeCoverageTracks reads the packets of every main track of a media file
// (the first main video and the first main audio track, video first), in ms
// of the file's timeline.
var probeCoverageTracks = func(ctx context.Context, source string) ([][]mediaSpan, error) {
	target, err := mediaTarget(source)
	if err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "stream=index,codec_name,codec_type",
		"-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "compact", target).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), probeFailure(err))
	}
	return coverageTracksFromProbe(string(out))
}

// coverageTracksFromProbe parses ffprobe's compact stream and packet output
// into the packets of each main track, video first.
func coverageTracksFromProbe(out string) ([][]mediaSpan, error) {
	main := mainTrackIndexes(parseAssetRestoreTracks(out))
	if len(main) == 0 {
		return nil, fmt.Errorf("the media has no main video track")
	}
	slot := map[string]int{}
	for i, idx := range main {
		slot[strconv.Itoa(idx)] = i
	}
	packets := make([][]mediaSpan, len(main))
	for _, line := range strings.Split(out, "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		if section != "packet" {
			continue
		}
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		i, ok := slot[fields["stream_index"]]
		if !ok {
			continue
		}
		pts, ptsErr := strconv.ParseFloat(fields["pts_time"], 64)
		if ptsErr != nil {
			continue
		}
		duration, _ := strconv.ParseFloat(fields["duration_time"], 64) //nolint:errcheck // an unknown duration counts as 0
		start := int64(pts*1000 + 0.5)
		packets[i] = append(packets[i], mediaSpan{start, start + int64(max(duration, 0)*1000+0.5)})
	}
	for i := range packets {
		sort.Slice(packets[i], func(a, b int) bool { return packets[i][a].StartMs < packets[i][b].StartMs })
	}
	return packets, nil
}

// coverageRuns joins packets whose gap is at most spliceToleranceMs.
func coverageRuns(packets []mediaSpan) []mediaSpan {
	var runs []mediaSpan
	for _, p := range packets {
		if n := len(runs); n > 0 && p.StartMs <= runs[n-1].EndMs+spliceToleranceMs {
			runs[n-1].EndMs = max(runs[n-1].EndMs, p.EndMs)
			continue
		}
		runs = append(runs, p)
	}
	return runs
}

// rowTolerance is how much of a row's range a track may lack and still hold
// the row: spliceToleranceMs, and never more than a tenth of the row.
func rowTolerance(lengthMs int64) int64 {
	return min(spliceToleranceMs, lengthMs/10)
}

// fileLedgerOffset proves where a file sits on the chapter's ledger timeline:
// the one offset (ledger ms minus file ms) under which every run of the file's
// main video starts at a ledger row's start and ends at a ledger row's end,
// within spliceToleranceMs. A file whose runs fit the ledger at more than one
// offset, as a file of whole segments fits a run of equal segments wherever
// it is shifted by whole segments, or at none, proves nothing.
func fileLedgerOffset(video []mediaSpan, rows []*foghornpb.DVRSegmentRepairRow) (int64, bool) {
	runs := coverageRuns(video)
	if len(runs) == 0 || len(rows) == 0 {
		return 0, false
	}
	near := func(at int64, edge func(*foghornpb.DVRSegmentRepairRow) int64) bool {
		for _, r := range rows {
			if d := edge(r) - at; d <= spliceToleranceMs && d >= -spliceToleranceMs {
				return true
			}
		}
		return false
	}
	start := func(r *foghornpb.DVRSegmentRepairRow) int64 { return r.GetMediaStartMs() }
	end := func(r *foghornpb.DVRSegmentRepairRow) int64 { return r.GetMediaEndMs() }
	var fits []int64
	for _, r := range rows {
		offset := r.GetMediaStartMs() - runs[0].StartMs
		ok := true
		for _, run := range runs {
			if !near(run.StartMs+offset, start) || !near(run.EndMs+offset, end) {
				ok = false
				break
			}
		}
		if ok && !slices.ContainsFunc(fits, func(f int64) bool { return f-offset <= spliceToleranceMs && offset-f <= spliceToleranceMs }) {
			fits = append(fits, offset)
		}
	}
	if len(fits) != 1 {
		return 0, false
	}
	return fits[0], true
}

// coveredLedgerRows names the rows the file holds, its timeline mapped to the
// ledger's by offsetMs: on every main track a packet starts inside the row's
// range and the track's media covers that range but for rowTolerance. A row
// spans its segment's decoding times, where the chapter finalize puts it, and
// its pictures play later by the segment's picture lead: the video track
// (the first) is compared over the row's range moved by each lead leads
// names for the row, and the row is held only under every one of them.
func coveredLedgerRows(tracks [][]mediaSpan, rows []*foghornpb.DVRSegmentRepairRow, offsetMs int64, leads func(name string) []int64) []string {
	if len(tracks) == 0 {
		return nil
	}
	runs := make([][]mediaSpan, len(tracks))
	for i, packets := range tracks {
		runs[i] = coverageRuns(packets)
	}
	var names []string
	for _, r := range rows {
		start, end := r.GetMediaStartMs()-offsetMs, r.GetMediaEndMs()-offsetMs
		if end <= start {
			continue
		}
		held := true
		for _, lead := range leads(r.GetSegmentName()) {
			for i, packets := range tracks {
				from, to := start, end
				if i == 0 {
					from, to = start+lead, end+lead
				}
				if !trackCovers(packets, runs[i], from, to) {
					held = false
				}
			}
		}
		if held {
			names = append(names, r.GetSegmentName())
		}
	}
	return names
}

// trackCovers reports whether a packet of the track starts in [from, to)
// and its runs cover that range but for rowTolerance.
func trackCovers(packets, runs []mediaSpan, from, to int64) bool {
	if !slices.ContainsFunc(packets, func(p mediaSpan) bool { return p.StartMs >= from && p.StartMs < to }) {
		return false
	}
	var covered int64
	for _, run := range runs {
		covered += max(0, min(to, run.EndMs)-max(from, run.StartMs))
	}
	return covered >= to-from-rowTolerance(to-from)
}

// noLead compares every row's pictures over its own range.
func noLead(string) []int64 { return []int64{0} }

// mediaSpanOf is the first packet start and the last packet end over every
// track.
func mediaSpanOf(tracks [][]mediaSpan) (mediaSpan, bool) {
	var span mediaSpan
	found := false
	for _, packets := range tracks {
		for _, p := range packets {
			if !found {
				span, found = p, true
				continue
			}
			span.StartMs, span.EndMs = min(span.StartMs, p.StartMs), max(span.EndMs, p.EndMs)
		}
	}
	return span, found
}

// heldByContent is the one place the ledger rows a settle names come from. It
// places file, the media published now or the rebuilt file about to be
// published, on the chapter's ledger and names the rows it holds there
// (placeRestoredFile): a row with a stored copy only when that copy's content
// is in the file at its place, never by overlap, name, duration or
// timestamps. chapter comes from a plan read after this run's last commit, so
// rows restored in the run are compared with their new copies. Rows it cannot
// compare, and stored copies the file does not hold, are named in w and stay
// unsettled; when the file's place cannot be proven it names no row. placed
// is passed to placeRestoredFile.
func heldByContent(ctx context.Context, w io.Writer, chapter *foghornpb.DVRSegmentRepairChapter, file string, placed map[string]int64) (filePlacement, [][]mediaSpan, error) {
	tracks, err := probeCoverageTracks(ctx, file)
	if err != nil {
		return filePlacement{}, nil, err
	}
	placement, err := placeRestoredFile(ctx, file, tracks, chapter.GetLedger(), placed)
	if err != nil {
		return filePlacement{}, nil, err
	}
	writeNoObject(w, chapter.GetChapterId(), placement.noObject)
	if placement.reason != "" {
		_, _ = fmt.Fprintf(w, "Chapter %s: where its media sits among its %d ledger segments cannot be proven: %s. No segment is settled as held, and the chapter keeps its segment copies\n",
			chapter.GetChapterId(), len(chapter.GetLedger()), placement.reason)
		placement.covered = nil
		return placement, tracks, nil
	}
	var kept []string
	for _, r := range chapter.GetLedger() {
		name := r.GetSegmentName()
		if r.GetDownloadUrl() != "" && !slices.Contains(placement.noObject, name) && !slices.Contains(placement.covered, name) {
			kept = append(kept, name)
		}
	}
	if len(kept) > 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: its media does not hold the content of the stored copies of %s; they stay unsettled\n",
			chapter.GetChapterId(), strings.Join(kept, ", "))
	}
	if len(placement.uncompared) > 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: %s have no stored copy to compare with its media and are not reclaimed; they stay unsettled until a copy is compared\n",
			chapter.GetChapterId(), strings.Join(placement.uncompared, ", "))
	}
	return placement, tracks, nil
}

// recordChapterCoverage records in the chapter's provenance which of its
// ledger rows the media a plain operator restore published holds
// (heldByContent), and the span of that media, by probing it (source): until
// then no row counts as held by it and reclaim keeps every copy. When the
// file's place on the ledger cannot be proven, it records nothing and the
// chapter keeps every copy.
func recordChapterCoverage(ctx context.Context, w io.Writer, client chapterCoverageClient, tenantID, dvrHash string, chapter *foghornpb.DVRSegmentRepairChapter, source, attemptID string) error {
	placement, tracks, err := heldByContent(ctx, w, chapter, source, nil)
	if err != nil {
		return err
	}
	if placement.reason != "" {
		return nil
	}
	span, ok := mediaSpanOf(tracks)
	if !ok {
		return fmt.Errorf("the restored media has no packets")
	}
	offset, covered := placement.offsetMs, placement.covered
	if _, err = client.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
		TenantId: tenantID, DvrHash: dvrHash, ChapterId: chapter.GetChapterId(), RestoreAttemptId: attemptID, CoveredSegmentNames: covered,
		MediaStartMs: span.StartMs + offset, MediaEndMs: span.EndMs + offset,
	}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "Chapter %s: recorded that its restored media holds %d of its %d ledger segments\n",
		chapter.GetChapterId(), len(covered), len(chapter.GetLedger()))
	return nil
}

// restoredChapterCoverageClient is the part of the Foghorn client that finds
// a restored chapter's ledger rows and records which of them its file holds.
type restoredChapterCoverageClient interface {
	chapterCoverageClient
	PlanDVRSegmentRepair(ctx context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error)
}

// recordRestoredChapterCoverage records which ledger rows the file an
// operator restore just published as a chapter's media holds, probing that
// file (from). A restore that is not of a DVR chapter's media, or whose
// chapter Foghorn does not list as replaced by it, records nothing.
func recordRestoredChapterCoverage(ctx context.Context, w io.Writer, client restoredChapterCoverageClient, identity *commodorepb.AdminResolveAssetResponse, from, attemptID string) error {
	plan, err := client.PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{TenantId: identity.GetTenantId(), DvrHash: identity.GetDvrHash()})
	if err != nil {
		return err
	}
	for _, chapter := range plan.GetChapters() {
		if chapter.GetPlaybackArtifactHash() == identity.GetArtifactHash() && chapter.GetUnrecordedRestoreAttemptId() == attemptID {
			return recordChapterCoverage(ctx, w, client, identity.GetTenantId(), identity.GetDvrHash(), chapter, from, attemptID)
		}
	}
	return nil
}
