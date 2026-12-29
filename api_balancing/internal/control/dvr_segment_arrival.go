package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A ledger row gets media after the recording's chapters were built from the
// rows before it: a segment that reaches Foghorn late, a lost_local row whose
// file turns up again, or a segment an operator restores from a copy. Every
// such arrival goes through StoreArrivedDVRSegmentsTx, in the transaction
// that holds the recording's parent row, and after commit through
// RebuildChaptersForArrivedDVRSegments, which gives the chapters that lack
// the media a new version without ever losing published media.

var (
	// ErrDVRRecordingClosed refuses media for a recording that is deleted,
	// expired or aborted, or whose tenant is inactive or tombstoned.
	ErrDVRRecordingClosed = errors.New("the recording is deleted, expired or aborted, or its tenant is inactive")
	// ErrDVRSegmentTimingConflict refuses a segment that contradicts the
	// ledger: its row has other timing, or it overlaps other rows.
	ErrDVRSegmentTimingConflict = errors.New("the segment contradicts the ledger")
)

// ArrivedDVRSegment is one segment whose media arrived. S3Key is the row's
// storage key; Stored says storage holds the object with SizeBytes now,
// otherwise the row awaits its upload.
type ArrivedDVRSegment struct {
	SegmentName                          string
	MediaStartMs, MediaEndMs, DurationMs int64
	SizeBytes                            int64
	S3Key                                string
	Stored                               bool
	NodeID                               string
}

// ArrivedDVRSegmentsResult is what StoreArrivedDVRSegmentsTx did. Stored is
// what RebuildChaptersForArrivedDVRSegments takes after commit.
type ArrivedDVRSegmentsResult struct {
	// Sequences holds every accepted segment's ledger sequence, new or not.
	Sequences map[string]int64
	// Inserted are rows added for segments the ledger had no row for.
	Inserted []string
	// Restored are lost_local rows that hold media, or await it, again.
	Restored []string
	// Stored are rows that hold media now and did not before.
	Stored []string
	// Refused maps a segment to ErrDVRRecordingClosed or a wrapped
	// ErrDVRSegmentTimingConflict.
	Refused map[string]error
}

// StoreArrivedDVRSegmentsTx records arrived segment media in the ledger, in
// the caller's transaction after the caller locked the recording's parent row
// (LockDVRSegmentParent). For each segment:
//   - no row: a row is inserted with the next sequence when the segment
//     overlaps no row by more than dvrpolicy.SegmentFitToleranceMs;
//   - a lost_local row: the row keeps its sequence and timing and takes the
//     media when start, end and duration match it within that tolerance;
//   - a row with media and the same timing: nothing changes;
//   - otherwise: refused with ErrDVRSegmentTimingConflict.
//
// A closed recording refuses every segment and changes nothing. An ended
// recording whose stored media now ends later moves its ended_at, and its
// retention_until while that was ended_at + dvr_retention_days; its terminal
// chapters are extended through the new end by the next rebuild or backfill.
func StoreArrivedDVRSegmentsTx(ctx context.Context, tx *sql.Tx, tenantID, artifactHash string, segments []ArrivedDVRSegment) (ArrivedDVRSegmentsResult, error) {
	res := ArrivedDVRSegmentsResult{Sequences: map[string]int64{}, Refused: map[string]error{}}
	if len(segments) == 0 {
		return res, nil
	}
	q := foghorndb.New(tx)
	parent, err := q.GetArrivedDVRSegmentParent(ctx, foghorndb.GetArrivedDVRSegmentParentParams{ArtifactHash: artifactHash, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
		parent.Closed = true
	}
	if err != nil {
		return res, fmt.Errorf("read recording: %w", err)
	}
	if parent.Closed {
		for _, s := range segments {
			res.Refused[s.SegmentName] = ErrDVRRecordingClosed
		}
		return res, nil
	}

	names := make([]string, 0, len(segments))
	accepted := make([]ArrivedDVRSegment, 0, len(segments))
	seen := map[string]bool{}
	for _, s := range segments {
		switch {
		case seen[s.SegmentName]:
			continue
		case !dvrpolicy.ValidSegmentName(s.SegmentName) || s.S3Key == "" || s.DurationMs <= 0 || s.MediaEndMs <= s.MediaStartMs ||
			(s.Stored && s.SizeBytes <= 0):
			return res, fmt.Errorf("invalid arrived segment %.200q", s.SegmentName)
		}
		seen[s.SegmentName] = true
		names = append(names, s.SegmentName)
		accepted = append(accepted, s)
	}
	rows, err := q.ListArrivedDVRSegmentRows(ctx, foghorndb.ListArrivedDVRSegmentRowsParams{TenantID: tenantID, ArtifactHash: artifactHash, SegmentNames: names})
	if err != nil {
		return res, fmt.Errorf("read ledger rows: %w", err)
	}
	existing := make(map[string]foghorndb.ListArrivedDVRSegmentRowsRow, len(rows))
	for _, r := range rows {
		existing[r.SegmentName] = r
	}

	var absent, lost []ArrivedDVRSegment
	for _, s := range accepted {
		row, ok := existing[s.SegmentName]
		if !ok {
			absent = append(absent, s)
			continue
		}
		if !withinSegmentFit(row.MediaStartMs, s.MediaStartMs) || !withinSegmentFit(row.MediaEndMs, s.MediaEndMs) || !withinSegmentFit(row.DurationMs, s.DurationMs) {
			res.Refused[s.SegmentName] = fmt.Errorf("%w: the ledger row runs %s - %s (%d ms), the segment %s - %s (%d ms)",
				ErrDVRSegmentTimingConflict, dvrpolicy.WallTime(row.MediaStartMs), dvrpolicy.WallTime(row.MediaEndMs), row.DurationMs,
				dvrpolicy.WallTime(s.MediaStartMs), dvrpolicy.WallTime(s.MediaEndMs), s.DurationMs)
			continue
		}
		res.Sequences[s.SegmentName] = row.Sequence
		if row.Status == "lost_local" {
			lost = append(lost, s)
		}
	}

	if len(absent) > 0 {
		if absent, err = refuseOverlaps(ctx, q, tenantID, artifactHash, absent, &res); err != nil {
			return res, err
		}
	}
	if len(absent) > 0 {
		next, seqErr := q.GetNextDVRSegmentSequence(ctx, artifactHash)
		if seqErr != nil {
			return res, fmt.Errorf("read next sequence: %w", seqErr)
		}
		p := foghorndb.InsertArrivedDVRSegmentsParams{ArtifactHash: artifactHash, TenantID: tenantID}
		for i, s := range absent {
			p.SegmentNames = append(p.SegmentNames, s.SegmentName)
			p.Sequences = append(p.Sequences, next+int64(i))
			p.MediaStartMs = append(p.MediaStartMs, s.MediaStartMs)
			p.MediaEndMs = append(p.MediaEndMs, s.MediaEndMs)
			p.DurationMs = append(p.DurationMs, s.DurationMs)
			p.SizeBytes = append(p.SizeBytes, s.SizeBytes)
			p.S3Keys = append(p.S3Keys, s.S3Key)
			p.Stored = append(p.Stored, s.Stored)
			p.NodeIds = append(p.NodeIds, s.NodeID)
		}
		if err = q.InsertArrivedDVRSegments(ctx, p); err != nil {
			return res, fmt.Errorf("insert arrived segments: %w", err)
		}
		for i, s := range absent {
			res.Sequences[s.SegmentName] = next + int64(i)
			res.Inserted = append(res.Inserted, s.SegmentName)
			if s.Stored {
				res.Stored = append(res.Stored, s.SegmentName)
			}
		}
	}
	if len(lost) > 0 {
		p := foghorndb.RestoreArrivedLostDVRSegmentsParams{ArtifactHash: artifactHash, TenantID: tenantID}
		for _, s := range lost {
			p.SegmentNames = append(p.SegmentNames, s.SegmentName)
			p.SizeBytes = append(p.SizeBytes, s.SizeBytes)
			p.S3Keys = append(p.S3Keys, s.S3Key)
			p.Stored = append(p.Stored, s.Stored)
			p.NodeIds = append(p.NodeIds, s.NodeID)
		}
		restored, restoreErr := q.RestoreArrivedLostDVRSegments(ctx, p)
		if restoreErr != nil {
			return res, fmt.Errorf("restore lost segments: %w", restoreErr)
		}
		if restored != int64(len(lost)) {
			return res, fmt.Errorf("restored %d of %d lost_local rows: the ledger changed under the parent lock", restored, len(lost))
		}
		for _, s := range lost {
			res.Restored = append(res.Restored, s.SegmentName)
			if s.Stored {
				res.Stored = append(res.Stored, s.SegmentName)
			}
		}
	}

	var endMs int64
	for _, s := range append(append([]ArrivedDVRSegment(nil), absent...), lost...) {
		if s.Stored {
			endMs = max(endMs, s.MediaEndMs)
		}
	}
	if endMs > 0 {
		if _, err = q.ExtendDVREndToStoredMedia(ctx, foghorndb.ExtendDVREndToStoredMediaParams{EndMs: endMs, ArtifactHash: artifactHash, TenantID: tenantID}); err != nil {
			return res, fmt.Errorf("extend recording end: %w", err)
		}
	}
	sort.Strings(res.Stored)
	return res, nil
}

func withinSegmentFit(a, b int64) bool {
	return a-b <= dvrpolicy.SegmentFitToleranceMs && b-a <= dvrpolicy.SegmentFitToleranceMs
}

// refuseOverlaps refuses the absent segments that overlap a ledger row or
// each other, and returns the rest.
func refuseOverlaps(ctx context.Context, q *foghorndb.Queries, tenantID, artifactHash string, absent []ArrivedDVRSegment, res *ArrivedDVRSegmentsResult) ([]ArrivedDVRSegment, error) {
	p := foghorndb.ListDVRSegmentOverlapsParams{ArtifactHash: artifactHash, TenantID: tenantID, ToleranceMs: dvrpolicy.SegmentFitToleranceMs}
	for _, s := range absent {
		p.SegmentNames = append(p.SegmentNames, s.SegmentName)
		p.MediaStartMs = append(p.MediaStartMs, s.MediaStartMs)
		p.MediaEndMs = append(p.MediaEndMs, s.MediaEndMs)
	}
	overlaps, err := q.ListDVRSegmentOverlaps(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("read overlapping rows: %w", err)
	}
	for _, o := range overlaps {
		if res.Refused[o.Arrived] == nil {
			res.Refused[o.Arrived] = fmt.Errorf("%w: it overlaps ledger row %s (%s - %s)", ErrDVRSegmentTimingConflict,
				o.SegmentName, dvrpolicy.WallTime(o.MediaStartMs), dvrpolicy.WallTime(o.MediaEndMs))
		}
	}
	sorted := append([]ArrivedDVRSegment(nil), absent...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].MediaStartMs < sorted[j].MediaStartMs })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].MediaStartMs < sorted[i-1].MediaEndMs-dvrpolicy.SegmentFitToleranceMs {
			for _, s := range sorted[i-1 : i+1] {
				if res.Refused[s.SegmentName] == nil {
					res.Refused[s.SegmentName] = fmt.Errorf("%w: %s and %s overlap", ErrDVRSegmentTimingConflict, sorted[i-1].SegmentName, sorted[i].SegmentName)
				}
			}
		}
	}
	kept := absent[:0:0]
	for _, s := range absent {
		if res.Refused[s.SegmentName] == nil {
			kept = append(kept, s)
		}
	}
	return kept, nil
}

// ArrivedDVRChapterRebuilds is what RebuildChaptersForArrivedDVRSegments did
// for the chapters that lack stored media.
type ArrivedDVRChapterRebuilds struct {
	// Requeued chapters are finalized again from their segments; their
	// playback artifact serves the previous version until the new one is
	// published.
	Requeued []ResetChapter
	// Splice chapters lack stored segments while the ledger cannot supply
	// every segment their published media holds. Their media is rebuilt from
	// the published file and those segments (asset restore-segments); until
	// then nothing changes the chapter and its stored segments stay.
	Splice []DVRChapterAwaitingSplice
}

// DVRChapterAwaitingSplice is a chapter whose published media lacks stored
// segments that only a splice of the published file can add.
type DVRChapterAwaitingSplice struct {
	ChapterID string
	State     string
	Lacking   []string
	// Reason says why the ledger cannot supply the chapter's published media.
	Reason string
	// RestoreAttemptID is the operator restore that replaced the published
	// media after the chapter's last finalize, when a segment repair published
	// it and no repair settled it.
	RestoreAttemptID string
	// UnrecordedRestoreAttemptID is that restore, of any kind, while no
	// settle recorded which segments its media holds.
	UnrecordedRestoreAttemptID string
}

// RebuildChaptersForArrivedDVRSegments gives the chapters that lack arrived
// media a new version, after the transaction of StoreArrivedDVRSegmentsTx
// committed. Under the recording's chapter mutation lock it first extends
// the terminal chapters through an ended_at the arrival moved. Chapters the
// ledger can rebuild without losing media are returned to the finalization
// queue once each (RefinalizeChaptersForStoredSegments): never one that is
// still open, closed or finalizing, and the previous version keeps serving.
// Every other chapter that lacks stored media is reported in Splice and
// logged, and changes nothing: a reclaimed one stays reclaimed and reclaim
// never deletes a segment its media lacks. A nil stored considers every
// chapter of the recording.
func RebuildChaptersForArrivedDVRSegments(ctx context.Context, tenantID, artifactHash string, stored []string) (ArrivedDVRChapterRebuilds, error) {
	var out ArrivedDVRChapterRebuilds
	if db == nil {
		return out, sql.ErrConnDone
	}
	if err := extendTerminalChapters(ctx, tenantID, artifactHash); err != nil {
		return out, err
	}
	splice, err := ListDVRChaptersAwaitingSplice(ctx, tenantID, artifactHash)
	if err != nil {
		return out, err
	}
	// A splice chapter stays as it is: reopening a reclaimed one would only
	// hand it back to reclaim, which keeps the segments its media lacks.
	spliced := map[string]bool{}
	for _, c := range splice {
		for _, name := range c.Lacking {
			spliced[name] = true
		}
	}
	if stored != nil {
		stored = slices.DeleteFunc(slices.Clone(stored), func(name string) bool { return spliced[name] })
	}
	if stored == nil || len(stored) > 0 {
		if out.Requeued, err = RefinalizeChaptersForStoredSegments(ctx, tenantID, artifactHash, "", stored); err != nil {
			return out, err
		}
	}
	out.Splice = splice
	for _, c := range out.Splice {
		controlLogger().WithFields(logging.Fields{
			"dvr_hash": artifactHash, "tenant_id": tenantID, "chapter_id": c.ChapterID, "chapter_state": c.State, "segments": c.Lacking,
			"reason": c.Reason,
		}).Warn("Chapter lacks stored segments that only a splice of its published media can add; run asset restore-segments")
	}
	return out, nil
}

// ListDVRChaptersAwaitingSplice lists a recording's chapters whose published
// media lacks stored segments while the ledger cannot supply every segment
// that media holds.
func ListDVRChaptersAwaitingSplice(ctx context.Context, tenantID, artifactHash string) ([]DVRChapterAwaitingSplice, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	return ListDVRChaptersAwaitingSpliceOn(ctx, db, tenantID, artifactHash)
}

// ListDVRChaptersAwaitingSpliceOn is ListDVRChaptersAwaitingSplice on conn.
func ListDVRChaptersAwaitingSpliceOn(ctx context.Context, conn foghorndb.DBTX, tenantID, artifactHash string) ([]DVRChapterAwaitingSplice, error) {
	all, err := ListDVRChapterShortfallsOn(ctx, conn, tenantID, artifactHash)
	if err != nil {
		return nil, err
	}
	var out []DVRChapterAwaitingSplice
	for _, c := range all {
		if len(c.Lacking) > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// ListDVRChapterShortfallsOn returns every chapter of the recording whose
// published media the ledger cannot supply, with the reason and the stored
// segments it lacks, which may be none yet.
func ListDVRChapterShortfallsOn(ctx context.Context, conn foghorndb.DBTX, tenantID, artifactHash string) ([]DVRChapterAwaitingSplice, error) {
	rows, err := foghorndb.New(conn).ListDVRChapterLedgerSupply(ctx, foghorndb.ListDVRChapterLedgerSupplyParams{TenantID: tenantID, ArtifactHash: artifactHash})
	if err != nil {
		return nil, fmt.Errorf("read chapter ledger supply: %w", err)
	}
	var out []DVRChapterAwaitingSplice
	for _, r := range rows {
		reason := chapterLedgerShortfall(r.HeldUnstored, r.LedgerRows, int64(r.SegmentCount))
		var attempt, unrecorded string
		if r.RestoredAt.Valid && !r.RestoreSettled {
			unrecorded = r.RestoreAttemptID
			if r.RestoreSegmentRepair {
				attempt = r.RestoreAttemptID
			}
			reason = fmt.Sprintf("an operator restore replaced its published media at %s (%d ms); its database span describes the version before it",
				r.RestoredAt.Time.UTC().Format(time.RFC3339), r.RestoredDurationMs)
		}
		if reason != "" {
			out = append(out, DVRChapterAwaitingSplice{ChapterID: r.ChapterID, State: r.State, Lacking: r.Lacking, Reason: reason,
				RestoreAttemptID: attempt, UnrecordedRestoreAttemptID: unrecorded})
		}
	}
	return out, nil
}

// chapterLedgerShortfall says why the ledger cannot supply a chapter's
// published media, or returns "" when it can.
func chapterLedgerShortfall(heldUnstored, ledgerRows, segmentCount int64) string {
	switch {
	case heldUnstored > 0:
		return fmt.Sprintf("%d segments its published media holds are no longer in storage", heldUnstored)
	case ledgerRows < segmentCount:
		return fmt.Sprintf("its published media holds %d segments, the ledger has rows for %d of them", segmentCount, ledgerRows)
	}
	return ""
}

// extendTerminalChapters gives media an arrival added past a recording's end
// a chapter: the last chapter's end moves through the new ended_at within its
// interval, and the terminal backfill materializes the intervals after it.
func extendTerminalChapters(ctx context.Context, tenantID, artifactHash string) error {
	pending, err := foghorndb.New(db).GetDVRTerminalChapterBackfill(ctx, foghorndb.GetDVRTerminalChapterBackfillParams{ArtifactHash: artifactHash, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !pending.Pending) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read terminal chapter backfill: %w", err)
	}
	changed := false
	err = WithDVRChapterMutationTx(ctx, artifactHash, func(tx *sql.Tx) error {
		changed = false
		extended, txErr := extendTerminalChapterTx(ctx, tx, tenantID, artifactHash, pending.EndedAtMs)
		if txErr != nil {
			return txErr
		}
		materialized, txErr := BackfillTerminalChaptersTx(ctx, tx, artifactHash, pending.EndedAtMs)
		changed = extended || materialized
		return txErr
	})
	if err != nil {
		return fmt.Errorf("extend terminal chapters: %w", err)
	}
	if changed {
		notifyChapterClosed()
	}
	return nil
}

// extendTerminalChapterTx moves the recording's last chapter's end through
// endedAtMs, within its interval.
func extendTerminalChapterTx(ctx context.Context, tx *sql.Tx, tenantID, artifactHash string, endedAtMs int64) (bool, error) {
	policy, ok, err := readDVRChapterPolicy(ctx, tx, artifactHash)
	if err != nil || !ok {
		return false, err
	}
	intervalSeconds := policy.EffectiveIntervalSeconds()
	if intervalSeconds <= 0 || endedAtMs <= 0 {
		return false, nil
	}
	n, err := foghorndb.New(tx).ExtendTerminalDVRChapterEnd(ctx, foghorndb.ExtendTerminalDVRChapterEndParams{
		IntervalMs: int64(intervalSeconds) * 1000, ThroughMs: endedAtMs, ArtifactHash: artifactHash, TenantID: tenantID,
	})
	if err != nil {
		return false, fmt.Errorf("extend terminal chapter: %w", err)
	}
	return n > 0, nil
}

// RebuildChaptersLackingStoredSegments is the durable trigger of chapter
// rebuilds: a periodic pass that returns to the finalization queue up to
// batch finalized or frozen chapters that lack a stored segment while the
// ledger supplies their published media, so a rebuild lost between an
// arrival's commit and RebuildChaptersForArrivedDVRSegments still happens. A
// requeued chapter leaves the states the pass selects, so a second pass finds
// nothing.
func RebuildChaptersLackingStoredSegments(ctx context.Context, batch int32, logger logging.Logger) (int, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	chapters, err := foghorndb.New(db).ListRequeuableDVRChapters(ctx, foghorndb.ListRequeuableDVRChaptersParams{
		ReclaimStaleSeconds: ChapterReclaimFreshness.Seconds(), RowLimit: batch,
	})
	if err != nil {
		return 0, err
	}
	total := 0
	for _, c := range chapters {
		requeued, requeueErr := RefinalizeChaptersForStoredSegments(ctx, c.TenantID, c.ArtifactHash, c.ChapterID, nil)
		if requeueErr != nil {
			logger.WithError(requeueErr).WithFields(logging.Fields{"dvr_hash": c.ArtifactHash, "chapter_id": c.ChapterID}).
				Warn("Requeue of a chapter lacking a stored segment failed")
			continue
		}
		for _, r := range requeued {
			logger.WithFields(logging.Fields{"dvr_hash": c.ArtifactHash, "chapter_id": r.ChapterID}).
				Info("Chapter lacks a stored segment; finalizing it again")
		}
		total += len(requeued)
	}
	return total, nil
}
