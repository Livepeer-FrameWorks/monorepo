package foghorndb

import (
	"context"
	"database/sql"
	"fmt"
)

// ChapterFinalizeJobID is the job ID of one chapter finalize attempt. Chapter
// finalization does not use processing_jobs; the attempt number in the ID is
// what fences progress, results, and Livepeer job claims to one dispatch.
func ChapterFinalizeJobID(attempt int32, chapterID string) string {
	return fmt.Sprintf("chapter-finalize-v2-%d-%s", attempt, chapterID)
}

// DVRDiagnosisChapterLimit bounds the chapter and finalize-queue lists of one
// diagnosis; a recording of an always-on stream accumulates chapters without
// end.
const DVRDiagnosisChapterLimit = 1000

type DVRDiagnosisRecording struct {
	ArtifactHash            string
	TenantID                string
	StreamInternalName      string
	InternalName            string
	Status                  string
	ErrorMessage            string
	OriginClusterID         string
	StorageClusterID        string
	FederatedPointer        bool
	StorageLocation         string
	SyncStatus              string
	SyncError               string
	LastSyncAttempt         sql.NullTime
	SyncNodeID              string
	FailureCount            int32
	DtshSynced              bool
	DtshStatus              string
	DtshFailureCount        int32
	StartedAt               sql.NullTime
	EndedAt                 sql.NullTime
	DurationSeconds         int64
	SizeBytes               int64
	RetentionUntil          sql.NullTime
	FrozenAt                sql.NullTime
	ChapterMode             string
	ChapterIntervalSeconds  int32
	ChapterBackfillComplete bool
	IngestGeneration        string
	StartDispatchState      string
}

// GetDVRDiagnosisRecording reads one DVR row by hash without a tenant filter;
// its only caller is the platform-operator DiagnoseDVR RPC.
func (q *Queries) GetDVRDiagnosisRecording(ctx context.Context, dvrHash string) (DVRDiagnosisRecording, error) {
	var r DVRDiagnosisRecording
	err := q.db.QueryRowContext(ctx, `
		SELECT artifact_hash, tenant_id::text,
		       COALESCE(stream_internal_name, ''), COALESCE(internal_name, ''),
		       COALESCE(status, ''), COALESCE(error_message, ''),
		       COALESCE(origin_cluster_id, ''), COALESCE(storage_cluster_id, ''), federated_pointer,
		       COALESCE(storage_location, ''), COALESCE(sync_status, ''), COALESCE(sync_error, ''),
		       last_sync_attempt, COALESCE(sync_node_id, ''), failure_count,
		       COALESCE(dtsh_synced, false), COALESCE(dtsh_status, ''), dtsh_failure_count,
		       started_at, ended_at, COALESCE(duration_seconds, 0)::bigint, COALESCE(size_bytes, 0),
		       retention_until, frozen_at,
		       COALESCE(dvr_chapter_mode, ''), COALESCE(dvr_chapter_interval, 0), dvr_chapter_backfill_complete,
		       COALESCE(ingest_generation::text, ''), COALESCE(dvr_start_dispatch->>'state', '')
		FROM foghorn.artifacts
		WHERE artifact_hash = $1 AND artifact_type = 'dvr'
	`, dvrHash).Scan(
		&r.ArtifactHash, &r.TenantID,
		&r.StreamInternalName, &r.InternalName,
		&r.Status, &r.ErrorMessage,
		&r.OriginClusterID, &r.StorageClusterID, &r.FederatedPointer,
		&r.StorageLocation, &r.SyncStatus, &r.SyncError,
		&r.LastSyncAttempt, &r.SyncNodeID, &r.FailureCount,
		&r.DtshSynced, &r.DtshStatus, &r.DtshFailureCount,
		&r.StartedAt, &r.EndedAt, &r.DurationSeconds, &r.SizeBytes,
		&r.RetentionUntil, &r.FrozenAt,
		&r.ChapterMode, &r.ChapterIntervalSeconds, &r.ChapterBackfillComplete,
		&r.IngestGeneration, &r.StartDispatchState,
	)
	return r, err
}

type DVRDiagnosisSegmentSummary struct {
	Count             int64
	FirstMediaStartMs int64
	LastMediaEndMs    int64
	TotalDurationMs   int64
	TotalSizeBytes    int64
}

func (q *Queries) GetDVRDiagnosisSegmentSummary(ctx context.Context, dvrHash string) (DVRDiagnosisSegmentSummary, error) {
	var s DVRDiagnosisSegmentSummary
	err := q.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MIN(media_start_ms), 0), COALESCE(MAX(media_end_ms), 0),
		       COALESCE(SUM(duration_ms), 0)::bigint, COALESCE(SUM(size_bytes), 0)::bigint
		FROM foghorn.dvr_segments
		WHERE artifact_hash = $1
	`, dvrHash).Scan(&s.Count, &s.FirstMediaStartMs, &s.LastMediaEndMs, &s.TotalDurationMs, &s.TotalSizeBytes)
	return s, err
}

type DVRDiagnosisStatusCount struct {
	Status string
	Count  int64
}

func (q *Queries) ListDVRDiagnosisSegmentStatusCounts(ctx context.Context, dvrHash string) ([]DVRDiagnosisStatusCount, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT status, COUNT(*)
		FROM foghorn.dvr_segments
		WHERE artifact_hash = $1
		GROUP BY status
		ORDER BY status
	`, dvrHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DVRDiagnosisStatusCount
	for rows.Next() {
		var c DVRDiagnosisStatusCount
		if err := rows.Scan(&c.Status, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type DVRDiagnosisGap struct {
	StartMs      int64
	EndMs        int64
	NextSequence int64
}

// ListDVRDiagnosisSegmentGaps returns up to limit gaps in media order and the
// total gap count. A gap starts at the furthest end of every earlier segment,
// so overlapping segments never report a false gap.
func (q *Queries) ListDVRDiagnosisSegmentGaps(ctx context.Context, dvrHash string, limit int32) ([]DVRDiagnosisGap, int64, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT prior_end, media_start_ms, sequence, COUNT(*) OVER ()
		FROM (
			SELECT media_start_ms, sequence,
			       MAX(media_end_ms) OVER (
			           ORDER BY media_start_ms, sequence
			           ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
			       ) AS prior_end
			FROM foghorn.dvr_segments
			WHERE artifact_hash = $1
		) ordered
		WHERE prior_end IS NOT NULL AND media_start_ms > prior_end
		ORDER BY media_start_ms, sequence
		LIMIT $2
	`, dvrHash, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []DVRDiagnosisGap
	var total int64
	for rows.Next() {
		var g DVRDiagnosisGap
		if err := rows.Scan(&g.StartMs, &g.EndMs, &g.NextSequence, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, g)
	}
	return out, total, rows.Err()
}

type DVRDiagnosisChapter struct {
	ChapterID            string
	Mode                 string
	State                string
	StartMs              int64
	EndMs                int64
	IsCurrent            bool
	FinalizeAttempts     int32
	LastFailureReason    string
	FinalizeNodeID       string
	FinalizeStartedAt    sql.NullTime
	FrozenAt             sql.NullTime
	ReclaimStartedAt     sql.NullTime
	CreatedAt            sql.NullTime
	SegmentCount         int32
	HasGaps              bool
	PlaybackArtifactHash string
	ActualMediaStartMs   sql.NullInt64
	ActualMediaEndMs     sql.NullInt64
	// The chapter's playback artifact: its stored media and .dtsh index. A
	// recording has no media file or index of its own. PlaybackDtshSynced is
	// invalid when this cell holds no row for the playback artifact.
	PlaybackSyncStatus  string
	PlaybackDtshSynced  sql.NullBool
	PlaybackDtshVersion sql.NullInt64
	PlaybackDtshStatus  string
	// PlaybackSyncError is why the playback artifact's media is not stored yet.
	PlaybackSyncError string
}

const dvrDiagnosisChapterColumns = `
	c.chapter_id, c.mode, c.state, c.start_ms, c.end_ms, c.is_current, c.finalize_attempts,
	COALESCE(c.last_failure_reason, ''), COALESCE(c.finalize_node_id, ''),
	c.finalize_started_at, c.frozen_at, c.reclaim_started_at, c.created_at,
	c.segment_count, c.has_gaps, COALESCE(c.playback_artifact_hash, ''),
	c.actual_media_start_ms, c.actual_media_end_ms,
	COALESCE(pa.sync_status, ''), CASE WHEN pa.artifact_hash IS NULL THEN NULL ELSE COALESCE(pa.dtsh_synced, false) END, pa.dtsh_version, COALESCE(pa.dtsh_status, ''),
	COALESCE(pa.sync_error, '')`

const dvrDiagnosisChapterSource = `
	foghorn.dvr_chapters c
	LEFT JOIN foghorn.artifacts pa ON pa.artifact_hash = c.playback_artifact_hash`

// ListDVRDiagnosisChapters returns the latest limit chapters of a recording,
// ordered by start_ms.
func (q *Queries) ListDVRDiagnosisChapters(ctx context.Context, dvrHash string, limit int32) ([]DVRDiagnosisChapter, error) {
	return q.listDVRDiagnosisChapters(ctx, `
		SELECT * FROM (
			SELECT `+dvrDiagnosisChapterColumns+`
			FROM `+dvrDiagnosisChapterSource+`
			WHERE c.artifact_hash = $1
			ORDER BY c.start_ms DESC, c.chapter_id DESC
			LIMIT $2
		) latest
		ORDER BY start_ms, chapter_id
	`, dvrHash, limit)
}

// ListDVRDiagnosisPendingFinalize returns the recording's chapters in the
// finalize queue (closed or finalizing), oldest first as the queue drains them.
func (q *Queries) ListDVRDiagnosisPendingFinalize(ctx context.Context, dvrHash string, limit int32) ([]DVRDiagnosisChapter, error) {
	return q.listDVRDiagnosisChapters(ctx, `
		SELECT `+dvrDiagnosisChapterColumns+`
		FROM `+dvrDiagnosisChapterSource+`
		WHERE c.artifact_hash = $1 AND c.state IN ('closed', 'finalizing')
		ORDER BY c.created_at, c.chapter_id
		LIMIT $2
	`, dvrHash, limit)
}

func (q *Queries) listDVRDiagnosisChapters(ctx context.Context, query, dvrHash string, limit int32) ([]DVRDiagnosisChapter, error) {
	rows, err := q.db.QueryContext(ctx, query, dvrHash, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DVRDiagnosisChapter
	for rows.Next() {
		var c DVRDiagnosisChapter
		if err := rows.Scan(
			&c.ChapterID, &c.Mode, &c.State, &c.StartMs, &c.EndMs, &c.IsCurrent, &c.FinalizeAttempts,
			&c.LastFailureReason, &c.FinalizeNodeID,
			&c.FinalizeStartedAt, &c.FrozenAt, &c.ReclaimStartedAt, &c.CreatedAt,
			&c.SegmentCount, &c.HasGaps, &c.PlaybackArtifactHash,
			&c.ActualMediaStartMs, &c.ActualMediaEndMs,
			&c.PlaybackSyncStatus, &c.PlaybackDtshSynced, &c.PlaybackDtshVersion, &c.PlaybackDtshStatus,
			&c.PlaybackSyncError,
		); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type DVRDiagnosisLeftOutSegment struct {
	ChapterID    string
	Sequence     int64
	SegmentName  string
	MediaStartMs int64
	MediaEndMs   int64
	Status       string
	// ChapterLeftOut is how many segments the chapter lacks in all, of which
	// at most the limit are listed.
	ChapterLeftOut int64
}

// ListDVRDiagnosisLeftOutSegments returns, for each of the recording's
// chapters that hold a finalized artifact, the ledger segments that start
// inside its window but lie outside the media that artifact holds: the first
// perChapterLimit of each chapter in media order, with the chapter's total.
// The ownership and the four conditions are those of
// HasDVRChapterLackingStoredSegment. Unlike that query it reads reclaimed
// chapters too, the state undelete rebuilds chapters in, and every segment
// status: a segment lost or never uploaded is media the recording took that
// the chapter lacks as well.
func (q *Queries) ListDVRDiagnosisLeftOutSegments(ctx context.Context, dvrHash string, perChapterLimit int32) ([]DVRDiagnosisLeftOutSegment, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT chapter_id, sequence, segment_name, media_start_ms, media_end_ms, status, chapter_left_out
		FROM (
			SELECT c.chapter_id, s.sequence, s.segment_name, s.media_start_ms, s.media_end_ms, s.status,
			       ROW_NUMBER() OVER (PARTITION BY c.chapter_id ORDER BY s.media_start_ms, s.sequence) AS position,
			       COUNT(*) OVER (PARTITION BY c.chapter_id) AS chapter_left_out
			FROM foghorn.dvr_segments s
			JOIN foghorn.dvr_chapters c
			  ON c.artifact_hash = s.artifact_hash AND c.start_ms <= s.media_start_ms AND c.end_ms > s.media_start_ms
			WHERE s.artifact_hash = $1
			  AND c.state IN ('finalized', 'frozen', 'reclaimed')
			  AND (s.sequence = ANY(c.source_omitted_sequences)
			    OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
			    OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
			    OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms))
		) ranked
		WHERE position <= $2
		ORDER BY media_start_ms, sequence
	`, dvrHash, perChapterLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DVRDiagnosisLeftOutSegment
	for rows.Next() {
		var s DVRDiagnosisLeftOutSegment
		if err := rows.Scan(&s.ChapterID, &s.Sequence, &s.SegmentName, &s.MediaStartMs, &s.MediaEndMs, &s.Status, &s.ChapterLeftOut); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
