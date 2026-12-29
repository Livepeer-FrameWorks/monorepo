package dvrpolicy

import (
	"fmt"
	"sort"
	"time"
)

// SegmentFitToleranceMs is how far a restored segment's derived timing may
// sit from the ledger rows around it and still continue them. The ledger's
// times are the recording playlist's PROGRAM-DATE-TIME and EXTINF, written
// in whole milliseconds, and Mist derives both from the video PTS of each
// segment's first keyframe; a segment's video PTS therefore matches its row
// to the millisecond (recorded segments match their gaps to within 1 ms).
// 20 ms is ten times that rounding and below one frame at
// 30 fps, so a segment one frame off is still refused as not continuous.
const SegmentFitToleranceMs = 20

// LedgerSpan is one ledger row's wall-clock span in Unix milliseconds.
type LedgerSpan struct {
	Name           string
	StartMs, EndMs int64
}

// MediaSegment is a segment file's media timing: the PTS of its first video
// packet and the end of its last one, in milliseconds.
type MediaSegment struct {
	Name           string
	FirstMs, EndMs int64
}

// Anchor ties the media timeline to the wall clock: a ledger row whose media
// was read, with the row's start and the first PTS of that media.
type Anchor struct {
	Name          string
	LedgerStartMs int64
	MediaFirstMs  int64
}

// LedgerGap is a span no ledger row covers, between the rows Before and After.
type LedgerGap struct {
	StartMs, EndMs int64
	Before, After  string
}

// SegmentPlacement is a restored segment's derived ledger timing and the gap
// it fills, or, with OnLostRow, the timing of the lost_local row it restores.
type SegmentPlacement struct {
	Name                       string
	StartMs, EndMs, DurationMs int64
	Gap                        LedgerGap
	OnLostRow                  bool
}

// SegmentRefusal is a segment that is not added, with the reason.
type SegmentRefusal struct {
	Name, Reason string
}

// FilledGap is a ledger gap the placed segments fill completely.
type FilledGap struct {
	LedgerGap
	Segments int
}

// FitResult is the outcome of FitSegments. InLedger names the files the
// ledger already holds a row for; OffsetsMs are the media timelines' offsets
// to the wall clock that placed segments.
type FitResult struct {
	Placed     []SegmentPlacement
	Refused    []SegmentRefusal
	InLedger   []string
	FilledGaps []FilledGap
	OffsetsMs  []int64
}

// LedgerGaps returns the spans longer than SegmentFitToleranceMs that no row
// covers, between the first row's start and the last row's end.
func LedgerGaps(rows []LedgerSpan) []LedgerGap {
	sorted := append([]LedgerSpan(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartMs < sorted[j].StartMs })
	var gaps []LedgerGap
	var covered int64
	var coveredBy string
	for i, row := range sorted {
		if i > 0 && row.StartMs-covered > SegmentFitToleranceMs {
			gaps = append(gaps, LedgerGap{StartMs: covered, EndMs: row.StartMs, Before: coveredBy, After: row.Name})
		}
		if i == 0 || row.EndMs > covered {
			covered, coveredBy = row.EndMs, row.Name
		}
	}
	return gaps
}

type mediaRun []MediaSegment

func (r mediaRun) first() int64 { return r[0].FirstMs }
func (r mediaRun) end() int64   { return r[len(r)-1].EndMs }

func near(a, b int64) bool { return a-b <= SegmentFitToleranceMs && b-a <= SegmentFitToleranceMs }

// FitSegments derives each file's wall-clock timing from its media and
// places it in the ledger gap it fills. A media timeline's offset to the wall
// clock comes from the gaps themselves: runs of PTS-continuous files whose
// lengths match ledger gaps vote for the offset that lines them up with those
// gaps, and an offset is accepted when two or more runs fit gaps exactly
// under it and no other offset fits as many, or when an anchor confirms it.
// Each accepted offset places the runs that fill a gap from the row before to
// the row after; another media timeline (PTS restarted) is found the same way
// among the runs left. Every file not placed is refused with the reason.
func FitSegments(rows []LedgerSpan, media []MediaSegment, anchors []Anchor) FitResult {
	names := make([]string, len(rows))
	for i, row := range rows {
		names[i] = row.Name
	}
	return FitSegmentsInGaps(LedgerGaps(rows), names, media, anchors)
}

// FitSegmentsInGaps is FitSegments for a ledger given by its gaps and the
// names of its rows, as Foghorn's plan returns it.
func FitSegmentsInGaps(gaps []LedgerGap, ledgerNames []string, media []MediaSegment, anchors []Anchor) FitResult {
	var result FitResult
	inLedger := make(map[string]bool, len(ledgerNames))
	for _, name := range ledgerNames {
		inLedger[name] = true
	}
	seen := map[string]bool{}
	var files []MediaSegment
	for _, m := range media {
		switch {
		case inLedger[m.Name]:
			result.InLedger = append(result.InLedger, m.Name)
		case seen[m.Name]:
			result.Refused = append(result.Refused, SegmentRefusal{m.Name, "named twice in the source"})
		case m.EndMs <= m.FirstMs:
			result.Refused = append(result.Refused, SegmentRefusal{m.Name, "its media has no video duration"})
		default:
			files = append(files, m)
		}
		seen[m.Name] = true
	}
	sort.Slice(files, func(i, j int) bool { return files[i].FirstMs < files[j].FirstMs })
	// A file continues the run whose media ends where its media starts. Files
	// of different media timelines may overlap in PTS, so an overlap alone
	// refuses nothing; CheckPlacements refuses a placement that overlaps.
	var runs []mediaRun
	for _, f := range files {
		joined := false
		for i := range runs {
			if near(f.FirstMs, runs[i].end()) {
				runs[i] = append(runs[i], f)
				joined = true
				break
			}
		}
		if !joined {
			runs = append(runs, mediaRun{f})
		}
	}

	usedGap := make([]bool, len(gaps))
	remaining := runs
	var primary *int64
	for len(remaining) > 0 {
		offset, fits, ok := bestOffset(remaining, gaps, usedGap, anchors)
		if !ok || len(fits) == 0 {
			break
		}
		if primary == nil {
			primary = &offset
		}
		result.OffsetsMs = append(result.OffsetsMs, offset)
		var left []mediaRun
		for i, run := range remaining {
			g, fit := fits[i]
			if !fit {
				left = append(left, run)
				continue
			}
			usedGap[g] = true
			result.FilledGaps = append(result.FilledGaps, FilledGap{LedgerGap: gaps[g], Segments: len(run)})
			for _, f := range run {
				start := f.FirstMs + offset
				duration := f.EndMs - f.FirstMs
				result.Placed = append(result.Placed, SegmentPlacement{Name: f.Name, StartMs: start, EndMs: start + duration, DurationMs: duration, Gap: gaps[g]})
			}
		}
		remaining = left
	}
	for _, run := range remaining {
		reason := "no wall-clock time can be derived for its media: fewer than two runs of segments fit ledger gaps on one media timeline, and no ledger row's media anchors it"
		if primary != nil {
			reason = explainMisfit(run, *primary, gaps)
		}
		for _, f := range run {
			result.Refused = append(result.Refused, SegmentRefusal{f.Name, reason})
		}
	}
	sort.Slice(result.Placed, func(i, j int) bool { return result.Placed[i].StartMs < result.Placed[j].StartMs })
	sort.Slice(result.FilledGaps, func(i, j int) bool { return result.FilledGaps[i].StartMs < result.FilledGaps[j].StartMs })
	return result
}

// bestOffset picks the media-to-wall-clock offset under which the most runs
// fill a free gap exactly, and returns for each run index the gap it fills.
// The offset is refined to the median of the fitted runs' offsets.
func bestOffset(runs []mediaRun, gaps []LedgerGap, usedGap []bool, anchors []Anchor) (int64, map[int]int, bool) {
	var candidates []int64
	for _, run := range runs {
		for g, gap := range gaps {
			if !usedGap[g] && near(run.end()-run.first(), gap.EndMs-gap.StartMs) {
				candidates = append(candidates, gap.StartMs-run.first())
			}
		}
	}
	anchored := func(offset int64) bool {
		for _, a := range anchors {
			if near(offset, a.LedgerStartMs-a.MediaFirstMs) {
				return true
			}
		}
		return false
	}
	for _, a := range anchors {
		candidates = append(candidates, a.LedgerStartMs-a.MediaFirstMs)
	}
	type scored struct {
		offset int64
		fits   map[int]int
	}
	var all []scored
	for _, offset := range candidates {
		dup := false
		for _, s := range all {
			dup = dup || near(s.offset, offset)
		}
		if fits := fitsUnder(runs, gaps, usedGap, offset); !dup && len(fits) > 0 {
			all = append(all, scored{offset, fits})
		}
	}
	if len(all) == 0 {
		return 0, nil, false
	}
	best := all[0]
	for _, s := range all[1:] {
		if len(s.fits) > len(best.fits) || (len(s.fits) == len(best.fits) && anchored(s.offset) && !anchored(best.offset)) {
			best = s
		}
	}
	if !anchored(best.offset) {
		if len(best.fits) < 2 {
			return 0, nil, false
		}
		// Another offset that fits as many runs, some of them the same, leaves
		// those runs' wall-clock time undecided. One that fits other runs is
		// another media timeline, placed on a later pass.
		for _, s := range all {
			if near(s.offset, best.offset) || len(s.fits) < len(best.fits) {
				continue
			}
			for i := range s.fits {
				if _, shared := best.fits[i]; shared {
					return 0, nil, false
				}
			}
		}
	}
	var offsets []int64
	for i, g := range best.fits {
		offsets = append(offsets, gaps[g].StartMs-runs[i].first())
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
	offset := offsets[len(offsets)/2]
	// Runs that each fit within the tolerance at both ends can fit fewer under
	// the median, whose start is exact while the whole difference lands on the
	// end: the offset they all fit under is kept then.
	if refined := fitsUnder(runs, gaps, usedGap, offset); len(refined) >= len(best.fits) {
		return offset, refined, true
	}
	return best.offset, best.fits, true
}

func fitsUnder(runs []mediaRun, gaps []LedgerGap, usedGap []bool, offset int64) map[int]int {
	fits := map[int]int{}
	taken := map[int]bool{}
	for i, run := range runs {
		for g, gap := range gaps {
			if !usedGap[g] && !taken[g] && near(run.first()+offset, gap.StartMs) && near(run.end()+offset, gap.EndMs) {
				fits[i] = g
				taken[g] = true
				break
			}
		}
	}
	return fits
}

// explainMisfit says where a run's media lands on the wall clock under offset
// and why that does not fill a gap. Outside the gaps the ledger has rows.
func explainMisfit(run mediaRun, offset int64, gaps []LedgerGap) string {
	start, end := run.first()+offset, run.end()+offset
	where := fmt.Sprintf("its media lands at %s-%s", wall(start), wall(end))
	for _, gap := range gaps {
		if end <= gap.StartMs+SegmentFitToleranceMs || start >= gap.EndMs-SegmentFitToleranceMs {
			continue
		}
		switch {
		case start < gap.StartMs-SegmentFitToleranceMs:
			return fmt.Sprintf("%s and overlaps ledger row %s by %d ms", where, gap.Before, gap.StartMs-start)
		case end > gap.EndMs+SegmentFitToleranceMs:
			return fmt.Sprintf("%s and overlaps ledger row %s by %d ms", where, gap.After, end-gap.EndMs)
		default:
			return fmt.Sprintf("%s and fills %s s of the %s s ledger gap %s-%s; a repair fills whole gaps, from the row before to the row after",
				where, secs(end-start), secs(gap.EndMs-gap.StartMs), wall(gap.StartMs), wall(gap.EndMs))
		}
	}
	return where + ", which overlaps recorded ledger rows: no ledger gap is there"
}

// CheckPlacements returns the placed spans that do not fill ledger gaps:
// a span that overlaps a row or another span by more than
// SegmentFitToleranceMs, one outside every gap, and the spans of a gap that
// do not continue each other from the row before the gap to the row after it.
func CheckPlacements(rows []LedgerSpan, placed []LedgerSpan) []SegmentRefusal {
	var refused []SegmentRefusal
	sorted := append([]LedgerSpan(nil), placed...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartMs < sorted[j].StartMs })
	bad := map[string]bool{}
	for i, p := range sorted {
		for _, other := range append(append([]LedgerSpan(nil), rows...), sorted[:i]...) {
			if overlap := min(p.EndMs, other.EndMs) - max(p.StartMs, other.StartMs); overlap > SegmentFitToleranceMs {
				refused = append(refused, SegmentRefusal{p.Name, fmt.Sprintf("%s-%s overlaps %s by %d ms", wall(p.StartMs), wall(p.EndMs), other.Name, overlap)})
				bad[p.Name] = true
				break
			}
		}
	}
	inGap := map[string]bool{}
	for _, gap := range LedgerGaps(rows) {
		var chain []LedgerSpan
		for _, p := range sorted {
			if !bad[p.Name] && p.StartMs >= gap.StartMs-SegmentFitToleranceMs && p.EndMs <= gap.EndMs+SegmentFitToleranceMs {
				chain = append(chain, p)
				inGap[p.Name] = true
			}
		}
		if len(chain) == 0 {
			continue
		}
		at := gap.StartMs
		continuous := true
		for _, p := range chain {
			continuous = continuous && near(p.StartMs, at)
			at = p.EndMs
		}
		if !continuous || !near(at, gap.EndMs) {
			for _, p := range chain {
				refused = append(refused, SegmentRefusal{p.Name, fmt.Sprintf("the segments in the ledger gap %s-%s do not continue %s through to %s",
					wall(gap.StartMs), wall(gap.EndMs), gap.Before, gap.After)})
			}
		}
	}
	for _, p := range sorted {
		if !bad[p.Name] && !inGap[p.Name] {
			refused = append(refused, SegmentRefusal{p.Name, fmt.Sprintf("%s-%s is outside every ledger gap", wall(p.StartMs), wall(p.EndMs))})
		}
	}
	return refused
}

func secs(ms int64) string { return fmt.Sprintf("%.3f", float64(ms)/1000) }

// WallTime prints a Unix millisecond time as UTC, or as seconds when it is not one.
func WallTime(ms int64) string { return wall(ms) }

// wall prints a Unix millisecond time as UTC, or as seconds when it is not one.
func wall(ms int64) string {
	if ms < 1_000_000_000_000 {
		return secs(ms) + "s"
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}
