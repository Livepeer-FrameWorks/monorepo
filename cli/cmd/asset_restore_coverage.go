package cmd

import (
	"context"
	"fmt"
	"io"
	"os/exec"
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
// (the first main video and the first main audio track) as runs, in ms of the
// file's timeline. Packets closer than spliceToleranceMs join one run, so a
// run ends wherever a track has no media.
var probeCoverageTracks = func(ctx context.Context, source string) ([][]mediaSpan, error) {
	target, err := mediaTarget(source)
	if err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", mediaProtocols(source),
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "stream=index,codec_name,codec_type",
		"-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "compact", target).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe could not read %s: %w", redactURL(source), err)
	}
	return coverageTracksFromProbe(string(out))
}

// coverageTracksFromProbe parses ffprobe's compact stream and packet output
// into the runs of each main track.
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
	tracks := make([][]mediaSpan, len(main))
	for i, p := range packets {
		tracks[i] = coverageRuns(p)
	}
	return tracks, nil
}

// coverageRuns joins packets whose gap is at most spliceToleranceMs.
func coverageRuns(packets []mediaSpan) []mediaSpan {
	sorted := append([]mediaSpan(nil), packets...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartMs < sorted[j].StartMs })
	var runs []mediaSpan
	for _, p := range sorted {
		if n := len(runs); n > 0 && p.StartMs <= runs[n-1].EndMs+spliceToleranceMs {
			runs[n-1].EndMs = max(runs[n-1].EndMs, p.EndMs)
			continue
		}
		runs = append(runs, p)
	}
	return runs
}

// coveredLedgerRows names the rows whose whole media range the file holds on
// every main track, the file's timeline mapped to the ledger's by offsetMs. A
// row with a hole of more than spliceToleranceMs on any track is not covered.
func coveredLedgerRows(tracks [][]mediaSpan, rows []*foghornpb.DVRSegmentRepairRow, offsetMs int64) []string {
	if len(tracks) == 0 {
		return nil
	}
	var names []string
	for _, r := range rows {
		start, end := r.GetMediaStartMs()-offsetMs, r.GetMediaEndMs()-offsetMs
		if end <= start {
			continue
		}
		held := true
		for _, runs := range tracks {
			var covered int64
			for _, run := range runs {
				covered += max(0, min(end, run.EndMs)-max(start, run.StartMs))
			}
			if covered < end-start-spliceToleranceMs {
				held = false
				break
			}
		}
		if held {
			names = append(names, r.GetSegmentName())
		}
	}
	return names
}

// recordChapterCoverage records in the chapter's provenance which of its
// ledger rows the media an operator restore published holds, by probing that
// media (source): until then no row counts as held by it and reclaim keeps
// every copy. It deletes nothing.
func recordChapterCoverage(ctx context.Context, w io.Writer, client chapterCoverageClient, tenantID, dvrHash string, chapter *foghornpb.DVRSegmentRepairChapter, source, attemptID string) error {
	tracks, err := probeCoverageTracks(ctx, source)
	if err != nil {
		return err
	}
	covered := coveredLedgerRows(tracks, chapter.GetLedger(), chapter.GetActualMediaStartMs())
	if len(covered) == 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: its restored media holds none of its %d ledger segments; none is recorded as held\n",
			chapter.GetChapterId(), len(chapter.GetLedger()))
	}
	if _, err = client.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
		TenantId: tenantID, DvrHash: dvrHash, ChapterId: chapter.GetChapterId(), RestoreAttemptId: attemptID, CoveredSegmentNames: covered,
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
