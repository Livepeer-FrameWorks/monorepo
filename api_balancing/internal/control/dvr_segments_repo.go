package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// DVR PER-SEGMENT LEDGER
// foghorn.dvr_segments is the durable record of every recorded segment for
// a DVR artifact. Foghorn is the source of truth; the sidecar reports
// segments via the helmsman control stream and never queries this table.
//
// Chapter finalization reads bounded ranges from this table to remux
// the canonical .mkv. A 'lost_local' row inside a chapter range moves
// that chapter to state='failed_source_missing'; trailing lost_local rows
// at the terminal tail may be trimmed so the playable prefix still becomes
// a chapter artifact.

// DVRSegmentRow is a row from foghorn.dvr_segments.
type DVRSegmentRow struct {
	ArtifactHash   string
	SegmentName    string
	Sequence       int64
	MediaStartMs   int64
	MediaEndMs     int64
	DurationMs     int64
	SizeBytes      sql.NullInt64
	S3Key          string
	Status         string
	DropReason     sql.NullString
	CreatedAt      time.Time
	UploadedAt     sql.NullTime
	DeletedLocalAt sql.NullTime
	DroppedAt      sql.NullTime
}

// ErrDVRSegmentTerminal is returned when the parent DVR artifact rejects
// new segment rows. Callers should not retry; the sidecar drops the segment.
var ErrDVRSegmentTerminal = errors.New("dvr artifact in terminal state; segment rejected")

// ErrDVRSegmentTimingMismatch is returned when a RecordDVRSegment retry (or
// heal-from-lost_local attempt) supplies timing that does not match the
// ledger row's recorded (media_start_ms, media_end_ms, duration_ms). A wrong
// file with the same name must never claim an existing sequence — accepting
// it would corrupt chapter placement.
var ErrDVRSegmentTimingMismatch = errors.New("dvr segment timing mismatch; refusing to reuse sequence")

// errTxRollbackNoop is returned from a database.WithRetryablePostgresTx
// callback that decided to change nothing, so the helper rolls the
// transaction back instead of committing. It is not retryable; callers
// translate it to their no-op result.
var errTxRollbackNoop = errors.New("transaction rolled back without changes")

// rollbackQuiet rolls back a transaction, ignoring sql.ErrTxDone (which
// fires when Commit already succeeded). Real rollback errors are silently
// dropped; in this package the only callers commit-or-die so a failed
// rollback after a failed commit means the work is gone either way.
func rollbackQuiet(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		// best-effort; nothing actionable for the caller
		_ = err //nolint:errcheck
	}
}

// dvrSegmentTerminalStatuses are statuses where new ledger inserts are
// refused. Matches the manifest-permission rejection set so the two sides
// stay aligned.
var dvrSegmentTerminalStatuses = map[string]struct{}{
	"finalizing":        {},
	"completed":         {},
	"completed_partial": {},
	"failed":            {},
	"deleted":           {},
}

var dvrSegmentRecoveryInsertStatuses = map[string]struct{}{
	"completed":         {},
	"completed_partial": {},
	"failed":            {},
}

// InsertDVRSegment inserts a new segment row in 'pending' status and assigns
// a monotonic sequence per artifact. Returns the assigned sequence,
// uploaded=true when the row already exists settled in S3 (uploaded or
// deleted_local): the segment needs no upload, and repeat=true when the row
// already existed and the call changed nothing (every existing status except a
// healed lost_local row).
//
// Refuses inserts when the parent artifact is in a terminal state — that
// path returns ErrDVRSegmentTerminal so the caller can emit
// DVRSegmentDropped(was_uploaded=false) instead of looping a doomed retry.
// Startup recovery can opt in to inserting missing rows for finalized
// artifacts after it has recovered timing from a local DVR manifest.
//
// Sequence is computed as max(sequence)+1 inside the same transaction so
// concurrent inserts on the same artifact stay monotonic. The unique index
// idx_foghorn_dvr_segments_sequence enforces the invariant.
func InsertDVRSegment(
	ctx context.Context,
	tenantID string,
	artifactHash, segmentName, s3Key string,
	mediaStartMs, mediaEndMs, durationMs int64,
	allowRecoveryInsert bool,
) (seq int64, uploaded, repeat bool, err error) {
	if db == nil {
		return 0, false, false, sql.ErrConnDone
	}
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		seq, uploaded, repeat = 0, false, false
		// Lock the tenant-owned parent under (hash, tenant_id): confirming and holding the tenant-owned
		// artifact row scopes every segment read/write in this transaction to that tenant. A hash not owned
		// by tenantID resolves to no row and is rejected as not-found.
		qtx := foghorndb.New(tx)
		lockedStatus, scanErr := qtx.LockDVRSegmentParent(ctx, foghorndb.LockDVRSegmentParentParams{ArtifactHash: artifactHash, TenantID: tenantID})
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("dvr artifact %s not found", artifactHash)
			}
			return fmt.Errorf("lookup artifact: %w", scanErr)
		}
		artifactStatus := lockedStatus.String
		// If a segment by this name already exists (e.g. retry from sidecar OR a
		// reappearance after lost_local), validate timing before reusing the
		// sequence. The strict (media_start_ms, media_end_ms, duration_ms)
		// equality is the safety check: a wrong file with the same name must not
		// heal a gap or claim a sequence belonging to a different segment.
		//
		// For lost_local rows with matching timing, transition back to 'pending'
		// (heal) and reuse the sequence. The sidecar can then upload normally and
		// MarkDVRSegmentUploaded will succeed from 'pending'.
		//
		// The 'finalizing' state still needs retry support — FinalizeDVR asks the
		// sidecar to retry pending rows after claiming finalization. Fully
		// terminal artifacts still reject retry attempts.
		existing, lookupErr := qtx.GetExistingDVRSegment(ctx, foghorndb.GetExistingDVRSegmentParams{ArtifactHash: artifactHash, SegmentName: segmentName})
		if lookupErr == nil {
			// Strict timing match guards against wrong-file-same-name corruption.
			if existing.MediaStartMs != mediaStartMs || existing.MediaEndMs != mediaEndMs || existing.DurationMs != durationMs {
				if !sameSegmentDifferentClockDomain(existing.MediaStartMs, existing.MediaEndMs, mediaStartMs, mediaEndMs, durationMs) {
					return ErrDVRSegmentTimingMismatch
				}
			}
			// The parent-terminal check only rejects retries for rows that are
			// already settled — uploaded (S3 has it) or deleted_local (already
			// evicted). Rows in pending / failed_upload / lost_local are NOT
			// settled even when the parent has reached completed/failed: the
			// recording finished but this segment never made it to S3. Allowing
			// the retry lets the seeded-completed-DVR + pending-segments case
			// (and any post-finalize race) actually upload.
			// A deleted recording keeps no segment: its bytes are being removed,
			// so a retry is refused and the sidecar's drop report settles the
			// row instead of reopening it as pending.
			if artifactStatus == "deleted" {
				return ErrDVRSegmentTerminal
			}
			switch existing.Status {
			case "lost_local":
				// Timing already validated above. Transition back to pending so
				// the sidecar can upload and MarkDVRSegmentUploaded can succeed.
				if healErr := qtx.HealLostDVRSegment(ctx, foghorndb.HealLostDVRSegmentParams{ArtifactHash: artifactHash, SegmentName: segmentName}); healErr != nil {
					return fmt.Errorf("heal lost_local: %w", healErr)
				}
			case "pending", "failed_upload":
				// Pre-upload state — retry is always permitted, parent state
				// doesn't matter. Caller mints a fresh presigned URL.
			case "uploaded", "deleted_local":
				// Settled: the object is already in S3, so the caller mints no
				// upload. A terminal parent (other than 'finalizing') rejects the
				// report outright.
				if _, terminal := dvrSegmentTerminalStatuses[artifactStatus]; terminal && artifactStatus != "finalizing" {
					return ErrDVRSegmentTerminal
				}
				uploaded = true
			}
			repeat = existing.Status != "lost_local"
			seq = existing.Sequence
			return nil
		} else if !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("lookup existing segment: %w", lookupErr)
		}

		if _, terminal := dvrSegmentTerminalStatuses[artifactStatus]; terminal {
			if _, recoverable := dvrSegmentRecoveryInsertStatuses[artifactStatus]; !allowRecoveryInsert || !recoverable {
				return ErrDVRSegmentTerminal
			}
		}

		if allowRecoveryInsert && s3Key == "" {
			return ErrDVRSegmentTerminal
		}

		nextSeq, seqErr := qtx.GetNextDVRSegmentSequence(ctx, artifactHash)
		if seqErr != nil {
			return fmt.Errorf("assign sequence: %w", seqErr)
		}

		if insertErr := qtx.InsertPendingDVRSegment(ctx, foghorndb.InsertPendingDVRSegmentParams{
			ArtifactHash: artifactHash, SegmentName: segmentName, Sequence: nextSeq,
			MediaStartMs: mediaStartMs, MediaEndMs: mediaEndMs, DurationMs: durationMs, S3Key: s3Key,
		}); insertErr != nil {
			return fmt.Errorf("insert segment: %w", insertErr)
		}
		// Chapters are laid out from the first recorded media, not from the
		// moment the recorder reported that it started.
		if mediaStartMs >= unixEpochMsFloor {
			if anchorErr := qtx.AnchorDVRStartAtFirstMedia(ctx, foghorndb.AnchorDVRStartAtFirstMediaParams{
				ArtifactHash: artifactHash, TenantID: tenantID, MediaStartMs: mediaStartMs,
			}); anchorErr != nil {
				return fmt.Errorf("anchor recording start: %w", anchorErr)
			}
		}
		seq = nextSeq
		return nil
	})
	if err != nil {
		return 0, false, false, err
	}
	return seq, uploaded, repeat, nil
}

// unixEpochMsFloor separates wall-clock segment times (Unix ms) from
// recording-relative ones.
const unixEpochMsFloor = int64(1_000_000_000_000)

func sameSegmentDifferentClockDomain(existingStartMs, existingEndMs, incomingStartMs, incomingEndMs, durationMs int64) bool {
	if durationMs <= 0 || existingEndMs-existingStartMs != durationMs || incomingEndMs-incomingStartMs != durationMs {
		return false
	}
	existingAbsolute := existingStartMs >= unixEpochMsFloor
	incomingAbsolute := incomingStartMs >= unixEpochMsFloor
	return existingAbsolute != incomingAbsolute
}

// MarkDVRSegmentUploaded transitions a segment row to 'uploaded' and stamps
// the confirmed S3 size; the first upload also moves the recording's parent
// row to 's3'/'in_progress' on this cell's backend. No-op (no error) if the
// row is already uploaded —
// the sidecar may resend the mark on retry. lost_local is NOT a permitted
// source state for this transition: a wrong file with the same name must not
// heal a gap. Startup recovery uses RecordDVRSegment's strict timing match to
// take the row back to 'pending' before this can succeed.
func MarkDVRSegmentUploaded(ctx context.Context, tenantID, artifactHash, segmentName string, sizeBytes int64) error {
	if db == nil {
		return sql.ErrConnDone
	}
	err := foghorndb.New(db).MarkDVRSegmentUploaded(ctx, foghorndb.MarkDVRSegmentUploadedParams{
		ArtifactHash: artifactHash, SegmentName: segmentName, SizeBytes: sql.NullInt64{Int64: sizeBytes, Valid: true}, TenantID: tenantID,
		StorageClusterID: localClusterID, BackendID: localBackendFingerprint(),
	})
	if err != nil {
		return fmt.Errorf("mark uploaded: %w", err)
	}
	return nil
}

// MarkDVRSegmentsUploaded is MarkDVRSegmentUploaded for several segments of one recording in one
// statement; sizes[i] is the size of names[i]. It returns how many segment rows changed and the
// recording's status.
func MarkDVRSegmentsUploaded(ctx context.Context, tenantID, artifactHash string, names []string, sizes []int64) (marked int64, parentStatus string, err error) {
	if db == nil {
		return 0, "", sql.ErrConnDone
	}
	row, err := foghorndb.New(db).MarkDVRSegmentsUploaded(ctx, foghorndb.MarkDVRSegmentsUploadedParams{
		ArtifactHash: artifactHash, SegmentNames: names, SegmentSizes: sizes, TenantID: tenantID,
		StorageClusterID: localClusterID, BackendID: localBackendFingerprint(),
	})
	if err != nil {
		return 0, "", fmt.Errorf("mark uploaded: %w", err)
	}
	return row.MarkedSegments, row.ParentStatus, nil
}

func DVRSegmentProgress(ctx context.Context, tenantID, artifactHash string) (segmentCount int64, sizeBytes int64, err error) {
	if db == nil {
		return 0, 0, sql.ErrConnDone
	}
	row, err := foghorndb.New(db).GetDVRSegmentProgress(ctx, foghorndb.GetDVRSegmentProgressParams{ArtifactHash: artifactHash, TenantID: tenantID})
	return row.SegmentCount, row.SizeBytes, err
}

// markDVRSegmentsDropped transitions one recording's segment rows to
// deleted_local (uploaded before eviction; chapter finalization can recover
// from S3) or lost_local (lost before upload) in one statement and returns
// how many rows changed. drop_reason is recorded for ops triage.
//
// Only live source states transition. Excluding the terminal states
// (deleted_local, lost_local, reclaimed) keeps a delayed or duplicate
// Helmsman report from regressing a fully reclaimed row back to
// deleted_local, so repeated reports are no-ops. An uploaded segment is
// never lost: S3 holds it. The query's EXISTS predicate scopes the mutation
// to the tenant-owned parent DVR. A retryable database error replays the
// statement, since one failure refuses every report in the batch.
func markDVRSegmentsDropped(
	ctx context.Context,
	conn *sql.DB,
	tenantID, artifactHash string,
	segmentNames []string,
	reason string,
	wasUploaded bool,
) (int64, error) {
	if conn == nil {
		return 0, sql.ErrConnDone
	}
	target := "lost_local"
	if wasUploaded {
		target = "deleted_local"
	}
	var affected int64
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var markErr error
		affected, markErr = foghorndb.New(conn).MarkDVRSegmentsDropped(ctx, foghorndb.MarkDVRSegmentsDroppedParams{
			TargetStatus: target, DropReason: reason, WasUploaded: wasUploaded,
			ArtifactHash: artifactHash, SegmentNames: segmentNames, TenantID: tenantID,
		})
		return markErr
	})
	if err != nil {
		return 0, fmt.Errorf("mark dropped: %w", err)
	}
	return affected, nil
}

// recordLostDVRSegment records a segment lost before upload; internal
// chapter loss moves the chapter to state='failed_source_missing'. It
// reports whether the ledger changed; a loss of an already terminal or
// uploaded segment changes nothing.
//
// The mediaStart/mediaEnd/durationMs/sizeBytes args carry timing from the
// sidecar's DVRSegmentDropped event. They are only used when the row does
// not already exist: the terminal-rejection path reports a segment
// RecordDVRSegment refused, so there is no row to UPDATE. The inserted row
// lets the chapter finalization queue locate the missing segment on the
// chapter timeline and classify the overlapping chapter as
// failed_source_missing.
func recordLostDVRSegment(
	ctx context.Context,
	conn *sql.DB,
	tenantID, artifactHash, segmentName, reason string,
	mediaStartMs, mediaEndMs, durationMs int64,
	sizeBytes int64,
) (bool, error) {
	affected, err := markDVRSegmentsDropped(ctx, conn, tenantID, artifactHash, []string{segmentName}, reason, false)
	if err != nil {
		return false, err
	}
	if affected > 0 {
		return true, nil
	}
	if mediaStartMs <= 0 || mediaEndMs <= mediaStartMs {
		// No usable timing — log via caller; without timing we can't place
		// the gap on the timeline, so we'd render a no-op row.
		return false, fmt.Errorf("lost_local insert refused: missing media timing for %s/%s", artifactHash, segmentName)
	}
	var recorded bool
	// Insert under a tx so sequence assignment is monotonic against other
	// writers (RecordDVRSegment can race here even though the artifact is
	// terminal — Foghorn's terminal-state guard fires first, but in-flight
	// writes may still arrive).
	err = database.WithRetryablePostgresTx(ctx, conn, nil, func(tx *sql.Tx) error {
		// Confirm the tenant-owned parent under lock before writing a placeholder segment row, so a
		// lost_local tombstone is only ever created under the tenant that owns the DVR.
		qtx := foghorndb.New(tx)
		if _, scanErr := qtx.LockDVRSegmentParent(ctx, foghorndb.LockDVRSegmentParentParams{ArtifactHash: artifactHash, TenantID: tenantID}); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("lost_local insert refused: dvr %s not owned by tenant", artifactHash)
			}
			return fmt.Errorf("lock parent for lost_local: %w", scanErr)
		}
		nextSeq, scanErr := qtx.GetNextDVRSegmentSequence(ctx, artifactHash)
		if scanErr != nil {
			return fmt.Errorf("assign sequence for lost_local: %w", scanErr)
		}
		sizeArg := sql.NullInt64{Int64: sizeBytes, Valid: sizeBytes > 0}
		// The ON CONFLICT clause exists to handle the race where the row
		// gets inserted between the UPDATE above and this INSERT — we want
		// to win the race only against live source states. A delayed
		// was_uploaded=false drop must NOT regress a terminal row
		// (deleted_local / reclaimed / already lost_local) back to lost_local.
		written, insertErr := qtx.UpsertLostDVRSegment(ctx, foghorndb.UpsertLostDVRSegmentParams{
			ArtifactHash: artifactHash, SegmentName: segmentName, Sequence: nextSeq,
			MediaStartMs: mediaStartMs, MediaEndMs: mediaEndMs, DurationMs: durationMs,
			SizeBytes: sizeArg, DropReason: sql.NullString{String: reason, Valid: true},
		})
		if insertErr != nil {
			return fmt.Errorf("insert lost_local row: %w", insertErr)
		}
		recorded = written > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("record lost_local row: %w", err)
	}
	return recorded, nil
}

// ListEvictableDVRSegments returns segment names that are safe to delete
// locally for the given DVR. A segment is evictable iff:
//   - status='uploaded' (durable on S3 as recovery source), AND
//   - media_end_ms is past the rolling DVR window, AND
//   - every overlapping chapter is frozen or reclaimed (or none exists,
//     i.e. chapters mode is off).
//
// The chapter-state predicate is the load-bearing one: source segments
// stay pinned until every overlapping chapter is durable so chapter
// finalization always has a complete ledger to remux from. Used by the
// sidecar's storage-pressure path; routine eviction is owned by the
// chapter reclaim sweep, not the sidecar.
func ListEvictableDVRSegments(
	ctx context.Context,
	tenantID string,
	artifactHash string,
	windowSeconds int,
	maxCount int,
) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if windowSeconds <= 0 {
		return nil, nil
	}
	cutoffMs := time.Now().UnixMilli() - int64(windowSeconds)*1000
	if maxCount <= 0 {
		maxCount = 500
	}
	if maxCount > 1000 {
		maxCount = 1000
	}
	rows, err := foghorndb.New(db).ListEvictableDVRSegments(ctx, foghorndb.ListEvictableDVRSegmentsParams{
		ArtifactHash: artifactHash, MediaEndMs: cutoffMs, Limit: int32(maxCount), TenantID: tenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("list evictable: %w", err)
	}
	return rows, nil
}

// ListPendingDVRSegments returns segments that are still pending or have
// failed_upload, optionally older than a cutoff. Used during finalization
// to drive RetryDVRSegmentUpload in bounded batches.
func ListPendingDVRSegments(
	ctx context.Context,
	artifactHash string,
	olderThan time.Duration,
	limit int,
) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if limit <= 0 {
		limit = 500
	}
	if limit > 1000 {
		limit = 1000
	}
	cutoff := time.Now().Add(-olderThan)
	rows, err := foghorndb.New(db).ListPendingDVRSegments(ctx, foghorndb.ListPendingDVRSegmentsParams{
		ArtifactHash: artifactHash, Cutoff: cutoff, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// ListDVRSegmentsOwnedByChapter returns segment rows whose
// media_start_ms falls inside [startMs, endMs). The start-of-segment
// ownership rule ensures every segment belongs to exactly one chapter
// even when chapter boundaries don't align to segment boundaries, so
// finalized chapter MKVs don't overlap and a boundary-straddling
// segment isn't duplicated in two adjacent chapters.
//
// Index-backed via idx_foghorn_dvr_segments_media_order.
func ListDVRSegmentsOwnedByChapter(ctx context.Context, artifactHash string, startMs, endMs int64) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListDVRSegmentsOwnedByChapter(ctx, foghorndb.ListDVRSegmentsOwnedByChapterParams{
		ArtifactHash: artifactHash, MediaStartMs: startMs, MediaStartMs_2: endMs,
	})
	if err != nil {
		return nil, fmt.Errorf("list segments owned by chapter: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// ListDVRSegmentsForRange returns segment rows whose media-time range
// overlaps [startMs, endMs), ordered by (media_start_ms, sequence). When
// both startMs and endMs are 0, returns all rows for the artifact (admin
// only — chapter-aware callers always pass a bounded range, in keeping
// with the bounded-operations invariant for unbounded artifact lifetime).
//
// Index-backed via idx_foghorn_dvr_segments_media_order.
func ListDVRSegmentsForRange(ctx context.Context, artifactHash string, startMs, endMs int64) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	var rows []foghorndb.FoghornDvrSegment
	var err error
	if startMs == 0 && endMs == 0 {
		rows, err = foghorndb.New(db).ListAllDVRSegmentsForArtifact(ctx, artifactHash)
	} else {
		rows, err = foghorndb.New(db).ListDVRSegmentsForRange(ctx, foghorndb.ListDVRSegmentsForRangeParams{
			ArtifactHash: artifactHash, MediaEndMs: startMs, MediaStartMs: endMs,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("list segments for range: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// dvrSegmentCoverageGapToleranceMs absorbs the millisecond drift between one
// segment's playlist-derived end and the next segment's start. A missing
// segment spans at least one keyframe interval.
const dvrSegmentCoverageGapToleranceMs = 1000

// DVRSegmentsCoverRange reports whether ledger rows ordered by media start
// (ListDVRSegmentsForRange) cover [startMs, endMs) without a hole: every
// segment whose media starts in the range is recorded, including the one
// that runs past endMs.
func DVRSegmentsCoverRange(rows []DVRSegmentRow, startMs, endMs int64) bool {
	covered := startMs
	for _, r := range rows {
		if r.MediaStartMs > covered+dvrSegmentCoverageGapToleranceMs {
			return false
		}
		covered = max(covered, r.MediaEndMs)
		if covered >= endMs {
			return true
		}
	}
	return false
}

// LookupDVRSegmentsByName returns ledger rows matching (artifact_hash,
// segment_name) IN (...). Bounded by the caller-supplied name list (caller
// must page; current callers cap at ~500 names per call). Used by sidecar
// restart reconciliation to repopulate its in-memory local cache from
// what's actually on disk, without ever asking for "all segments for this
// DVR" — preserves the bounded-operations invariant for unbounded artifact
// lifetime.
func LookupDVRSegmentsByName(ctx context.Context, tenantID, artifactHash string, segmentNames []string) ([]DVRSegmentRow, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if len(segmentNames) == 0 {
		return nil, nil
	}
	// Use unnest($2::text[]) for the IN clause so the query plan stays a
	// single index scan over (artifact_hash, segment_name) regardless of
	// list size. The EXISTS predicate scopes the read to the tenant-owned parent DVR.
	rows, err := foghorndb.New(db).LookupDVRSegmentsByName(ctx, foghorndb.LookupDVRSegmentsByNameParams{
		ArtifactHash: artifactHash, SegmentNames: segmentNames, TenantID: tenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("lookup segments by name: %w", err)
	}
	return mapDVRSegmentRows(rows), nil
}

// MarkRemainingDVRSegmentsLost reclassifies every pending/failed_upload row
// for the artifact as lost_local with the given drop_reason. Used at the
// end of finalization to draw a hard line under the bounded retry window.
// Returns the number of rows reclassified.
func MarkRemainingDVRSegmentsLost(ctx context.Context, artifactHash, reason string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	n, err := foghorndb.New(db).MarkRemainingDVRSegmentsLost(ctx, foghorndb.MarkRemainingDVRSegmentsLostParams{ArtifactHash: artifactHash, DropReason: sql.NullString{String: reason, Valid: true}})
	if err != nil {
		return 0, fmt.Errorf("mark remaining lost: %w", err)
	}
	return n, nil
}

func mapDVRSegmentRows(rows []foghorndb.FoghornDvrSegment) []DVRSegmentRow {
	out := make([]DVRSegmentRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, DVRSegmentRow{
			ArtifactHash: row.ArtifactHash, SegmentName: row.SegmentName, Sequence: row.Sequence,
			MediaStartMs: row.MediaStartMs, MediaEndMs: row.MediaEndMs, DurationMs: row.DurationMs,
			SizeBytes: row.SizeBytes, S3Key: row.S3Key, Status: row.Status, DropReason: row.DropReason,
			CreatedAt: row.CreatedAt, UploadedAt: row.UploadedAt, DeletedLocalAt: row.DeletedLocalAt, DroppedAt: row.DroppedAt,
		})
	}
	return out
}

// dvrParentS3URL returns the S3 URL of a recording's segment prefix in this cell's store, or "" when no S3 client is
// configured. The parent row records it at finalization as the location of the recording's durable bytes.
func dvrParentS3URL(ctx context.Context, q *foghorndb.Queries, dvrHash, tenantID string) (string, error) {
	if s3Client == nil {
		return "", nil
	}
	row, err := q.GetDVRLifecycleContext(ctx, dvrHash)
	if err != nil {
		return "", err
	}
	return s3Client.BuildS3URL(s3Client.BuildDVRS3Key(tenantID, strings.TrimSpace(row.StreamInternalName.String), dvrHash)), nil
}
