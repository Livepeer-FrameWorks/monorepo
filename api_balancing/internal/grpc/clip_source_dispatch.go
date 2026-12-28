package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// resolveClipAbsoluteRangeMs converts an incoming CreateClipRequest's
// timing fields into an absolute Unix-ms range that the source
// dispatcher can compare against the live shm boundary, the rolling
// DVR window, and chapter ranges. The four legal modes from the
// gateway are:
//
//   - ABSOLUTE:  start_unix (seconds) + duration_sec (seconds)
//   - RELATIVE:  start_ms (seconds-from-stream-start) + stop_ms /
//     duration_sec
//   - DURATION:  start_unix OR start_ms + duration_sec
//   - CLIP_NOW:  negative start_unix relative to now + duration_sec
//
// RELATIVE / DURATION-from-media require the live stream's started_at
// (StreamStateManager carries this once the buffer fills); without it
// we cannot translate media offsets to wall-clock and the dispatch
// rejects the request rather than mis-routing it to LIVE/DVR/CHAPTER.
func resolveClipAbsoluteRangeMs(req *sharedpb.CreateClipRequest, streamInternalName string) (startMsAbs, endMsAbs int64, err error) {
	nowMs := time.Now().UnixMilli()
	mode := req.GetMode()
	durationMs := int64(0)
	if req.DurationSec != nil {
		durationMs = *req.DurationSec * 1000
	}

	resolveMediaStart := func() (int64, error) {
		ss := state.DefaultManager().GetStreamState(streamInternalName)
		if ss == nil || ss.StartedAt == nil {
			return 0, fmt.Errorf("relative clip needs live stream start time, but stream %s has no recorded StartedAt", streamInternalName)
		}
		return ss.StartedAt.UnixMilli(), nil
	}

	switch mode {
	case sharedpb.ClipMode_CLIP_MODE_ABSOLUTE:
		if req.StartUnix == nil {
			return 0, 0, fmt.Errorf("ABSOLUTE clip requires start_unix")
		}
		startMsAbs = *req.StartUnix * 1000
		if req.StopUnix != nil {
			endMsAbs = *req.StopUnix * 1000
		} else if durationMs > 0 {
			endMsAbs = startMsAbs + durationMs
		} else {
			return 0, 0, fmt.Errorf("ABSOLUTE clip requires stop_unix or duration_sec")
		}

	case sharedpb.ClipMode_CLIP_MODE_RELATIVE:
		if req.StartMs == nil {
			return 0, 0, fmt.Errorf("RELATIVE clip requires start_ms")
		}
		anchorMs, anchorErr := resolveMediaStart()
		if anchorErr != nil {
			return 0, 0, anchorErr
		}
		startMsAbs = anchorMs + (*req.StartMs * 1000)
		if req.StopMs != nil {
			endMsAbs = anchorMs + (*req.StopMs * 1000)
		} else if durationMs > 0 {
			endMsAbs = startMsAbs + durationMs
		} else {
			return 0, 0, fmt.Errorf("RELATIVE clip requires stop_ms or duration_sec")
		}

	case sharedpb.ClipMode_CLIP_MODE_DURATION:
		if durationMs <= 0 {
			return 0, 0, fmt.Errorf("DURATION clip requires positive duration_sec")
		}
		switch {
		case req.StartUnix != nil:
			startMsAbs = *req.StartUnix * 1000
		case req.StartMs != nil:
			anchorMs, anchorErr := resolveMediaStart()
			if anchorErr != nil {
				return 0, 0, anchorErr
			}
			startMsAbs = anchorMs + (*req.StartMs * 1000)
		default:
			return 0, 0, fmt.Errorf("DURATION clip requires start_unix or start_ms")
		}
		endMsAbs = startMsAbs + durationMs

	case sharedpb.ClipMode_CLIP_MODE_CLIP_NOW:
		if durationMs <= 0 {
			return 0, 0, fmt.Errorf("CLIP_NOW requires positive duration_sec")
		}
		startOffsetMs := -durationMs
		if req.StartUnix != nil {
			startOffsetMs = *req.StartUnix * 1000 // expected negative
		}
		startMsAbs = nowMs + startOffsetMs
		endMsAbs = startMsAbs + durationMs

	case sharedpb.ClipMode_CLIP_MODE_UNSPECIFIED:
		// Legacy callers may omit mode; treat StartUnix-only inputs as ABSOLUTE.
		if req.StartUnix != nil {
			startMsAbs = *req.StartUnix * 1000
			if req.StopUnix != nil {
				endMsAbs = *req.StopUnix * 1000
			} else if durationMs > 0 {
				endMsAbs = startMsAbs + durationMs
			} else {
				return 0, 0, fmt.Errorf("unspecified-mode clip requires stop_unix or duration_sec")
			}
		} else {
			return 0, 0, fmt.Errorf("clip mode is required")
		}

	default:
		return 0, 0, fmt.Errorf("unsupported clip mode %s", mode.String())
	}

	if endMsAbs <= startMsAbs {
		return 0, 0, fmt.Errorf("clip range non-positive after normalization [%d, %d)", startMsAbs, endMsAbs)
	}
	// Media after the live point does not exist yet. Accepting such a stop
	// would announce a length in clip.requested that the clip cannot have.
	if endMsAbs > nowMs+clipStopClockSkew.Milliseconds() {
		return 0, 0, fmt.Errorf("clip stop is %s after the live point; clips end at or before now", time.Duration(endMsAbs-nowMs)*time.Millisecond)
	}
	return startMsAbs, endMsAbs, nil
}

// clipStopClockSkew is how far past this Foghorn's clock a requested clip
// stop may lie, for callers whose clocks run ahead.
const clipStopClockSkew = 5 * time.Second

// pickClipSource decides which source feeds a clip harvest:
//   - LIVE        — the live shm window (last ~liveSHMWindow), available
//                   only while the stream is actually live
//   - DVR_ROLLING — the rolling DVR window of an actively recording
//                   (status='recording'|'starting') DVR
//   - CHAPTER     — one finalized chapter artifact whose state ∈
//                   {finalized, frozen, reclaimed}
//
// Selection is coverage-aware and best-effort. A source that *fully*
// covers the requested range wins outright, in priority order
// LIVE → DVR_ROLLING → CHAPTER. When no single source fully covers it,
// the source contributing the largest contiguous covered sub-range wins
// (ties broken LIVE > DVR > VOD) and the clip is harvested over that
// narrower fulfilled range. The request is rejected only when no source
// overlaps it at all — we never substitute the live buffer for a
// historical range it does not contain.
//
// No stitching: one clip is served from exactly one source artifact. A
// request spanning two chapters yields the best single-chapter overlap,
// not a join.

const liveSHMWindowMs = int64(mist.LiveClipWindow / time.Millisecond) // matches MistServer's default live look-ahead

type clipSourceDecision struct {
	kind                ipcpb.ClipPullRequest_SourceKind
	streamName          string // dvr+<internal_name> for DVR_ROLLING, vod+<artifact_hash> for CHAPTER
	sourceNodeID        string // recording/source node for live-style pulls when known
	dvrHash             string // populated for DVR_ROLLING
	chapterArtifactHash string // populated for CHAPTER
	chapterMediaStartMs int64  // CHAPTER: Unix ms of the chapter MKV's first media, 0 when unrecorded
	effectiveStartMs    int64  // fulfilled range start (== requested when fully covered)
	effectiveEndMs      int64  // fulfilled range end
	windowMs            int64  // how far back the source reaches; 0 when it keeps its media
	partial             bool   // fulfilled range narrower than requested
	coverageMs          int64  // effectiveEnd - effectiveStart, for logging
	reason              string // why this source / why partial, for logging
}

// clipCoverage is one candidate source's contiguous covered interval,
// already clipped to the requested range (so covStart >= requestStart
// and covEnd <= requestEnd). An empty streamName means the source is not
// a candidate (e.g. no active DVR, no overlapping chapter).
type clipCoverage struct {
	kind                ipcpb.ClipPullRequest_SourceKind
	streamName          string
	sourceNodeID        string
	dvrHash             string
	chapterArtifactHash string
	chapterMediaStartMs int64
	covStart            int64
	covEnd              int64
	windowMs            int64
}

// alignFulfilledClipSeconds converts a fulfilled millisecond range into the
// whole-second harvest bounds the processing pipeline works in (source_start_unix
// / source_stop_unix are Unix seconds). The stop always floors so we never claim
// media past the covered end. The start rounding depends on whether the start is
// a hard boundary:
//
//   - Soft start (startHard=false): the fulfilled start equals the request and
//     media extends behind it (a clip-now whose window lies inside the live shm
//     buffer). Floor, which preserves the duration of a whole-second request
//     because the start and end share the same sub-second remainder: a 30s
//     clip-now still harvests exactly 30s instead of losing a second.
//   - Hard start (startHard=true): the fulfilled start was clamped to a media
//     boundary with nothing before it — a DVR segment edge, a chapter edge, the
//     live-window edge, or a freshly-started stream's start. Ceil, so the
//     harvested and reported range stays inside proven media rather than
//     claiming earlier media that does not exist.
//
// ok is false when the range collapses below one second. Deriving the seconds in
// one place keeps the harvested range and the stored/returned range identical.
func alignFulfilledClipSeconds(startHard bool, startMs, endMs int64) (startUnix, stopUnix int64, ok bool) {
	stopUnix = endMs / 1000 // floor
	if startHard {
		startUnix = (startMs + 999) / 1000 // ceil: stay within proven media
	} else {
		startUnix = startMs / 1000 // floor: preserve duration; media extends behind
	}
	return startUnix, stopUnix, stopUnix > startUnix
}

// covers reports whether this candidate fully spans the requested range.
// Coverage is clipped to the request, so full coverage means the covered
// interval reaches both edges.
func (c clipCoverage) covers(reqStartMs, reqEndMs int64) bool {
	return c.streamName != "" && c.covStart <= reqStartMs && c.covEnd >= reqEndMs
}

// alignedDecision converts a candidate's raw covered interval into a decision
// whose effective range is already whole-second aligned (the granularity the
// harvest pipeline works in). ok is false when the candidate is empty or its
// overlap collapses below one second after alignment — i.e. it is not a usable
// clip source. Because alignment happens here, ranking compares the coverage
// that would actually be harvested, not a raw millisecond overlap that might
// later collapse.
func (c clipCoverage) alignedDecision(reqStartMs, reqEndMs int64) (clipSourceDecision, bool) {
	if c.streamName == "" || c.covEnd <= c.covStart {
		return clipSourceDecision{}, false
	}
	// The start is a hard media boundary whenever coverage had to clamp it
	// forward of the request (segment/chapter/stream-start/window edge); only
	// then does rounding round up to stay inside proven media.
	startHard := c.covStart > reqStartMs
	startUnix, stopUnix, ok := alignFulfilledClipSeconds(startHard, c.covStart, c.covEnd)
	if !ok {
		return clipSourceDecision{}, false
	}
	effStart := startUnix * 1000
	effEnd := stopUnix * 1000
	// "Full" is a property of the raw coverage spanning the request, not of the
	// aligned range — otherwise a now-anchored clip-now (sub-second request end)
	// would be flagged partial just for losing its sub-second tail to flooring.
	full := c.covers(reqStartMs, reqEndMs)
	reason := fmt.Sprintf("%s covers [%d,%d) of requested [%d,%d)",
		c.kind.String(), effStart, effEnd, reqStartMs, reqEndMs)
	if !full {
		reason = "best-effort " + reason
	}
	return clipSourceDecision{
		kind:                c.kind,
		streamName:          c.streamName,
		sourceNodeID:        c.sourceNodeID,
		dvrHash:             c.dvrHash,
		chapterArtifactHash: c.chapterArtifactHash,
		chapterMediaStartMs: c.chapterMediaStartMs,
		effectiveStartMs:    effStart,
		effectiveEndMs:      effEnd,
		windowMs:            c.windowMs,
		partial:             !full,
		coverageMs:          effEnd - effStart,
		reason:              reason,
	}, true
}

// chooseClipSource ranks the three candidates by the coverage they would
// actually harvest after whole-second alignment. The slice order
// {live, dvr, chap} encodes both the full-coverage priority and the partial
// tie-break (LIVE > DVR > VOD). Kept pure so a caller that discovers the chosen
// source is unroutable can re-rank with that candidate zeroed, without
// re-querying. A candidate whose overlap collapses below one second after
// alignment is not viable and is skipped, so a smaller-but-second-aligned
// source can still win instead of the whole request failing.
func chooseClipSource(reqStartMs, reqEndMs int64, live, dvr, chap clipCoverage) (clipSourceDecision, error) {
	ordered := []clipCoverage{live, dvr, chap}

	// Full coverage wins in priority order (viable candidates only).
	for _, c := range ordered {
		if dec, ok := c.alignedDecision(reqStartMs, reqEndMs); ok && !dec.partial {
			return dec, nil
		}
	}

	// Best-effort: largest aligned overlap; strict-greater so earlier
	// (higher-priority) candidates win ties.
	best := clipSourceDecision{}
	for _, c := range ordered {
		dec, ok := c.alignedDecision(reqStartMs, reqEndMs)
		if !ok {
			continue
		}
		if dec.coverageMs > best.coverageMs {
			best = dec
		}
	}
	if best.streamName == "" {
		return clipSourceDecision{}, fmt.Errorf("requested range [%d,%d) has no source with at least one whole second of live buffer, rolling DVR, or finalized chapter coverage", reqStartMs, reqEndMs)
	}
	return best, nil
}

func (s *FoghornGRPCServer) pickClipSource(ctx context.Context, tenantID, streamInternalName string, clipStartMs, clipEndMs int64) (clipSourceDecision, error) {
	live, dvr, chap, err := s.computeClipCoverages(ctx, tenantID, streamInternalName, clipStartMs, clipEndMs)
	if err != nil {
		return clipSourceDecision{}, err
	}
	return chooseClipSource(clipStartMs, clipEndMs, live, dvr, chap)
}

// computeClipCoverages gathers the covered interval each source can serve
// for the requested range. LIVE is assessed in-memory first; when it fully
// covers the request the recorded sources are not queried at all, keeping the
// common clip-now path off the DB critical path (and immune to DVR/chapter
// assessment errors). Otherwise DVR and CHAPTER are assessed against the DB.
func (s *FoghornGRPCServer) computeClipCoverages(ctx context.Context, tenantID, streamInternalName string, clipStartMs, clipEndMs int64) (live, dvr, chap clipCoverage, err error) {
	if clipEndMs <= clipStartMs {
		return live, dvr, chap, fmt.Errorf("invalid clip range [%d, %d)", clipStartMs, clipEndMs)
	}
	if tenantID == "" {
		return live, dvr, chap, fmt.Errorf("tenant_id is required for clip source dispatch")
	}
	nowMs := time.Now().UnixMilli()

	// LIVE — in-memory, no DB. Live is available only while the stream is
	// actually live; an absent/offline stream contributes nothing.
	var liveStartedAtMs int64
	liveAvailable := false
	if ss := state.DefaultManager().GetStreamState(streamInternalName); ss != nil && ss.StartedAt != nil && ss.Status == "live" {
		liveStartedAtMs = ss.StartedAt.UnixMilli()
		liveAvailable = true
	}
	liveStart, liveEnd := liveCoverageRange(liveStartedAtMs, liveAvailable, clipStartMs, clipEndMs, nowMs)
	live = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_LIVE, covStart: liveStart, covEnd: liveEnd, windowMs: liveSHMWindowMs}
	dvr = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING}
	chap = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_CHAPTER}
	if liveEnd > liveStart {
		live.streamName = streamInternalName
	}
	if live.covers(clipStartMs, clipEndMs) {
		return live, dvr, chap, nil
	}

	dvr, chap, err = s.computeRecordedCoverages(ctx, tenantID, streamInternalName, clipStartMs, clipEndMs)
	return live, dvr, chap, err
}

// computeRecordedCoverages assesses the DB-backed sources (rolling DVR and
// finalized chapters) for the requested range. Legitimately-unusable
// conditions (stopped, ambiguous origin, no recording node, no overlapping
// chapter) contribute zero coverage so the other sources can still serve;
// genuine DB errors propagate, because we must not downgrade to a shorter clip
// or claim "no media" when the truth is we could not assess the source.
func (s *FoghornGRPCServer) computeRecordedCoverages(ctx context.Context, tenantID, streamInternalName string, clipStartMs, clipEndMs int64) (dvr, chap clipCoverage, err error) {
	dvr = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_DVR_ROLLING}
	chap = clipCoverage{kind: ipcpb.ClipPullRequest_SOURCE_KIND_CHAPTER}

	// DVR_ROLLING — only when an actively-recording DVR with a known recording
	// node exists. findRecordingDVR reports unusable recordings as an empty
	// node with no error.
	dvrHash, dvrInternalName, dvrStartedAtMs, dvrStatus, dvrRecordingNode, dvrErr := s.findRecordingDVR(ctx, tenantID, streamInternalName)
	if dvrErr != nil {
		return dvr, chap, dvrErr
	}
	if dvrHash != "" && isActiveDVRStatusString(dvrStatus) && dvrRecordingNode != "" {
		cs, ce, windowMs, coverErr := s.rollingDVRCoverageRange(ctx, dvrHash, dvrStartedAtMs, clipStartMs, clipEndMs)
		if coverErr != nil {
			return dvr, chap, coverErr
		}
		if ce > cs {
			dvr.streamName = "dvr+" + dvrInternalName
			dvr.sourceNodeID = dvrRecordingNode
			dvr.dvrHash = dvrHash
			dvr.covStart = cs
			dvr.covEnd = ce
			dvr.windowMs = windowMs
		}
	}

	// CHAPTER — best single finalized chapter overlapping the range.
	ch, chErr := s.chapterArtifactBestOverlap(ctx, tenantID, streamInternalName, clipStartMs, clipEndMs)
	if chErr != nil {
		return dvr, chap, chErr
	}
	if ch.PlaybackArtifactHash != "" && ch.OverlapEnd > ch.OverlapStart {
		chap.streamName = "vod+" + ch.PlaybackArtifactHash
		chap.chapterArtifactHash = ch.PlaybackArtifactHash
		chap.chapterMediaStartMs = ch.MediaStartMs
		chap.covStart = ch.OverlapStart
		chap.covEnd = ch.OverlapEnd
	}

	return dvr, chap, nil
}

// liveCoverageRange returns the slice of [clipStartMs, clipEndMs) the live
// shm buffer can serve, or 0,0 when none. `live` must be true only when the
// source is actually available (stream live with a known StartedAt); an
// absent/offline stream contributes nothing so selection falls through to
// DVR/chapter instead of hard-failing. The lower bound is raised to
// startedAtMs so a freshly-started stream still filling its buffer does not
// claim coverage it does not have.
func liveCoverageRange(startedAtMs int64, live bool, clipStartMs, clipEndMs, nowMs int64) (covStart, covEnd int64) {
	if !live {
		return 0, 0
	}
	lowerBound := max(nowMs-liveSHMWindowMs, startedAtMs)
	covStart = max(clipStartMs, lowerBound)
	covEnd = min(clipEndMs, nowMs)
	if covEnd <= covStart {
		return 0, 0
	}
	return covStart, covEnd
}

// rollingDVRCoverageRange returns the largest contiguous interval of
// [startMs, endMs) the rolling DVR manifest (dvr+<internal_name>) can
// actually serve, or 0,0 when none, and the length of the rolling window (0
// when the recording keeps all its media).
//
// The lower bound is clamped to max(startMs, windowStart, dvrStartedAtMs):
// the rolling window is Mist's sliding live-DVR window (dvr_window_seconds
// long, independent of chapter rotation), and a request reaching back
// before the recording began can still take the overlapping tail. We walk
// the segment ledger and return the longest run with no hole, so a lost
// or reclaimed segment splits the run rather than silently serving a gap.
// `failed_upload` is deliberately NOT excluded: those rows have a local
// file present (only the S3 recovery push failed), and rolling-DVR
// playback runs from Mist/local — not from S3 recovery.
func (s *FoghornGRPCServer) rollingDVRCoverageRange(ctx context.Context, dvrHash string, dvrStartedAtMs, startMs, endMs int64) (covStart, covEnd, windowMs int64, err error) {
	if s.db == nil {
		return 0, 0, 0, fmt.Errorf("db not configured")
	}
	if endMs <= startMs {
		return 0, 0, 0, fmt.Errorf("invalid range: end <= start")
	}

	dvrWindowSec, err := foghorndb.New(s.db).GetDVRWindowSeconds(ctx, dvrHash)
	if err != nil {
		return 0, 0, 0, err
	}
	nowMs := time.Now().UnixMilli()
	lowerBound := max(startMs, dvrStartedAtMs)
	if dvrWindowSec.Valid && dvrWindowSec.Int32 > 0 {
		windowMs = int64(dvrWindowSec.Int32) * 1000
		lowerBound = max(lowerBound, nowMs-windowMs)
	}
	if endMs <= lowerBound {
		return 0, 0, 0, nil
	}

	segments, err := foghorndb.New(s.db).ListDVRCoverageSegments(ctx, foghorndb.ListDVRCoverageSegmentsParams{
		LowerBound: lowerBound, EndMs: endMs, ArtifactHash: dvrHash,
	})
	if err != nil {
		return 0, 0, 0, err
	}

	// Coalesce adjacent/overlapping segments into contiguous runs and keep
	// the longest. Ordered by media_start_ms so a gap (next seg_start past
	// the running edge) closes the current run.
	var bestStart, bestEnd, runStart, runEnd int64
	runActive := false
	for _, segment := range segments {
		segStart, segEnd := segment.SegStart, segment.SegEnd
		switch {
		case !runActive:
			runStart, runEnd = segStart, segEnd
			runActive = true
		case segStart <= runEnd:
			if segEnd > runEnd {
				runEnd = segEnd
			}
		default:
			if runEnd-runStart > bestEnd-bestStart {
				bestStart, bestEnd = runStart, runEnd
			}
			runStart, runEnd = segStart, segEnd
		}
		if runEnd >= endMs {
			break // a run reaching endMs is maximal; later runs start later, so shorter
		}
	}
	if runActive && runEnd-runStart > bestEnd-bestStart {
		bestStart, bestEnd = runStart, runEnd
	}
	if bestEnd <= bestStart {
		return 0, 0, 0, nil
	}
	return bestStart, bestEnd, windowMs, nil
}

func isActiveDVRStatusString(s string) bool {
	// finalizing excluded: FinalizeDVR has claimed the stop, so the
	// rolling manifest is no longer the canonical clip source — chapter
	// artifacts cover the historical range.
	switch s {
	case "starting", "recording":
		return true
	default:
		return false
	}
}

// findRecordingDVR returns the most recent DVR row for the source
// stream plus its current status. Caller decides whether to use it
// based on the status — only 'starting'/'recording' should serve as
// a DVR_ROLLING clip source.
func (s *FoghornGRPCServer) findRecordingDVR(ctx context.Context, tenantID, streamInternalName string) (dvrHash, dvrInternalName string, startedAtMs int64, status, recordingNodeID string, err error) {
	if s.db == nil {
		return "", "", 0, "", "", fmt.Errorf("db not configured")
	}
	if tenantID == "" {
		return "", "", 0, "", "", fmt.Errorf("tenant_id is required")
	}
	row, scanErr := foghorndb.New(s.db).FindLatestDVRForStream(ctx, foghorndb.FindLatestDVRForStreamParams{
		StreamInternalName: sql.NullString{String: streamInternalName, Valid: true}, TenantID: tenantID,
	})
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", 0, "", "", nil
		}
		return "", "", 0, "", "", scanErr
	}
	dvrHash = row.ArtifactHash
	dvrInternalName = row.InternalName
	startedAtMs = row.StartedAtMs
	status = row.Status.String
	if !isActiveDVRStatusString(status) || dvrHash == "" {
		return dvrHash, dvrInternalName, startedAtMs, status, "", nil
	}

	candidates, rowsErr := foghorndb.New(s.db).ListActiveDVRRecordingNodes(ctx, dvrHash)
	if rowsErr != nil {
		return "", "", 0, "", "", rowsErr
	}
	candidates = nonEmptyStrings(candidates)
	switch len(candidates) {
	case 0:
		return dvrHash, dvrInternalName, startedAtMs, status, "", nil
	case 1:
		return dvrHash, dvrInternalName, startedAtMs, status, candidates[0], nil
	default:
		// Ambiguous recording origin: no single node can serve the rolling
		// pull. This is not an infra error — it just means the rolling DVR
		// is not a usable clip source, so report no node and let the caller
		// fall through to chapter/live coverage.
		return dvrHash, dvrInternalName, startedAtMs, status, "", nil
	}
}

// chapterOverlap is the chapter a clip can be cut from: its playback
// artifact, the gap-free interval of the clip range its served version holds,
// its recorded media start, and its parent DVR.
type chapterOverlap struct {
	PlaybackArtifactHash string
	OverlapStart         int64
	OverlapEnd           int64
	MediaStartMs         int64
	DVRArtifactHash      string
}

// chapterArtifactBestOverlap returns the playable chapter of the given stream
// whose served version holds the longest gap-free part of [clipStartMs,
// clipEndMs). Searches across every DVR recording the stream has produced, so
// a clip from an old chapter works regardless of which DVR is currently
// active. A chapter's media span is its actual one when known (it can differ
// from the scheduled start_ms/end_ms when segment boundaries don't align to
// rotation), less the segments its version lacks, so the reported interval
// is media the artifact has. Returns a zero value when no chapter overlaps.
func (s *FoghornGRPCServer) chapterArtifactBestOverlap(ctx context.Context, tenantID, streamInternalName string, clipStartMs, clipEndMs int64) (chapterOverlap, error) {
	if s.db == nil {
		return chapterOverlap{}, fmt.Errorf("db not configured")
	}
	if tenantID == "" {
		return chapterOverlap{}, fmt.Errorf("tenant_id is required")
	}
	rows, err := foghorndb.New(s.db).ListDVRChapterOverlaps(ctx, foghorndb.ListDVRChapterOverlapsParams{
		ClipStartMs: clipStartMs, ClipEndMs: clipEndMs,
		StreamInternalName: sql.NullString{String: streamInternalName, Valid: true}, TenantID: tenantID,
	})
	if err != nil {
		return chapterOverlap{}, err
	}
	var best chapterOverlap
	for _, row := range rows {
		if row.PlaybackArtifactHash == "" || row.OverlapEnd-row.OverlapStart <= best.OverlapEnd-best.OverlapStart {
			// Rows come largest overlap first; a chapter's held run is never
			// longer than its overlap.
			continue
		}
		start, end := longestRunWithout(row.OverlapStart, row.OverlapEnd, row.LackingStarts, row.LackingEnds)
		if end-start > best.OverlapEnd-best.OverlapStart {
			best = chapterOverlap{
				PlaybackArtifactHash: row.PlaybackArtifactHash, OverlapStart: start, OverlapEnd: end,
				MediaStartMs: row.MediaStartMs, DVRArtifactHash: row.DvrArtifactHash,
			}
		}
	}
	return best, nil
}

// longestRunWithout returns the longest part of [start, end) that none of the
// holes [holeStarts[i], holeEnds[i]) touches. holeStarts is ascending.
func longestRunWithout(start, end int64, holeStarts, holeEnds []int64) (int64, int64) {
	var bestStart, bestEnd int64
	cursor := start
	for i := range holeStarts {
		if i >= len(holeEnds) {
			break
		}
		holeStart, holeEnd := max(holeStarts[i], start), min(holeEnds[i], end)
		if holeEnd <= holeStart {
			continue
		}
		if holeStart-cursor > bestEnd-bestStart {
			bestStart, bestEnd = cursor, holeStart
		}
		cursor = max(cursor, holeEnd)
	}
	if end-cursor > bestEnd-bestStart {
		bestStart, bestEnd = cursor, end
	}
	return bestStart, bestEnd
}

func nonEmptyStrings(values []string) []string {
	result := values[:0]
	for _, value := range values {
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}
