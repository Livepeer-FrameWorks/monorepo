package grpc

import (
	"context"
	"database/sql"

	"frameworks/api_control/internal/database/commodoredb"
)

type playbackPolicyValue struct {
	requiresAuth bool
	policy       string
	secret       sql.NullString
}

// playbackPolicyCounts counts the rows written with the new policy, including
// rows that already had it. Deleted rows are skipped. Chapters exclude those
// failed closed because their recording row is gone.
type playbackPolicyCounts struct {
	Recordings, Chapters, Clips int64
}

// changeStreamPlaybackPolicy changes one stream in the caller's transaction. The
// stream is written first and locks out the writers that copy its policy.
// Recordings are written before chapters, the order a chapter mint locks them.
// It returns sql.ErrNoRows for a stream that is not the tenant's.
func changeStreamPlaybackPolicy(ctx context.Context, tx *sql.Tx, tenantID, streamID string, next playbackPolicyValue, applyToExisting bool) (string, playbackPolicyCounts, error) {
	q := commodoredb.New(tx)
	var counts playbackPolicyCounts
	id, err := q.SetStreamPlaybackPolicy(ctx, commodoredb.SetStreamPlaybackPolicyParams{
		RequiresAuth: next.requiresAuth, PlaybackPolicy: next.policy, WebhookSecret: next.secret, StreamID: streamID, TenantID: tenantID,
	})
	if err != nil {
		return "", counts, err
	}
	recordings, err := q.SetStreamRecordingsPlaybackPolicy(ctx, commodoredb.SetStreamRecordingsPlaybackPolicyParams{
		RequiresAuth: next.requiresAuth, PlaybackPolicy: next.policy, WebhookSecret: next.secret,
		StreamID: streamID, TenantID: tenantID, ApplyToExisting: applyToExisting,
	})
	if err != nil {
		return "", counts, err
	}
	counts.Recordings = int64(len(recordings))
	if counts.Chapters, err = changeRecordingChapters(ctx, q, tenantID, recordings, next); err != nil {
		return "", counts, err
	}
	unowned, err := q.ListUnownedStreamChapters(ctx, commodoredb.ListUnownedStreamChaptersParams{StreamID: streamID, TenantID: tenantID})
	if err != nil {
		return "", counts, err
	}
	var unlinked, orphaned []string
	for _, chapter := range unowned {
		if chapter.RecordingMissing {
			orphaned = append(orphaned, chapter.VodHash)
		} else {
			unlinked = append(unlinked, chapter.VodHash)
		}
	}
	written, err := setChapters(ctx, q, tenantID, unlinked, next.requiresAuth, sql.NullString{String: next.policy, Valid: true}, next.secret)
	if err != nil {
		return "", counts, err
	}
	counts.Chapters += written
	if _, err = setChapters(ctx, q, tenantID, orphaned, true, sql.NullString{}, sql.NullString{}); err != nil {
		return "", counts, err
	}
	if applyToExisting {
		if counts.Clips, err = q.SetStreamClipsPlaybackPolicy(ctx, commodoredb.SetStreamClipsPlaybackPolicyParams{
			RequiresAuth: next.requiresAuth, PlaybackPolicy: next.policy, WebhookSecret: next.secret, StreamID: streamID, TenantID: tenantID,
		}); err != nil {
			return "", counts, err
		}
	}
	return id, counts, nil
}

// changeRecordingPlaybackPolicy changes one recording and its linked chapters
// in the caller's transaction. It returns sql.ErrNoRows for a recording that is
// deleted or not the tenant's.
func changeRecordingPlaybackPolicy(ctx context.Context, tx *sql.Tx, tenantID, target string, next playbackPolicyValue) (commodoredb.SetRecordingPlaybackPolicyRow, playbackPolicyCounts, error) {
	q := commodoredb.New(tx)
	row, err := q.SetRecordingPlaybackPolicy(ctx, commodoredb.SetRecordingPlaybackPolicyParams{
		RequiresAuth: next.requiresAuth, PlaybackPolicy: next.policy, WebhookSecret: next.secret, TargetID: target, TenantID: tenantID,
	})
	if err != nil {
		return row, playbackPolicyCounts{}, err
	}
	chapters, err := changeRecordingChapters(ctx, q, tenantID, []string{row.DvrHash}, next)
	return row, playbackPolicyCounts{Recordings: 1, Chapters: chapters}, err
}

func changeRecordingChapters(ctx context.Context, q *commodoredb.Queries, tenantID string, recordings []string, next playbackPolicyValue) (int64, error) {
	if len(recordings) == 0 {
		return 0, nil
	}
	hashes, err := q.ListRecordingChapterHashes(ctx, commodoredb.ListRecordingChapterHashesParams{DvrHashes: recordings, TenantID: tenantID})
	if err != nil {
		return 0, err
	}
	return setChapters(ctx, q, tenantID, hashes, next.requiresAuth, sql.NullString{String: next.policy, Valid: true}, next.secret)
}

func setChapters(ctx context.Context, q *commodoredb.Queries, tenantID string, hashes []string, requiresAuth bool, policy, secret sql.NullString) (int64, error) {
	if len(hashes) == 0 {
		return 0, nil
	}
	return q.SetChaptersPlaybackPolicy(ctx, commodoredb.SetChaptersPlaybackPolicyParams{
		Hashes: hashes, TenantID: tenantID, RequiresAuth: requiresAuth, PlaybackPolicy: policy, WebhookSecret: secret,
	})
}

// lockChapterParents holds the recording a chapter copies its policy from, and
// that recording's stream, until the chapter commits. The stream comes first,
// the order in which a stream policy change locks them; a deleted stream or a
// missing recording locks nothing.
func lockChapterParents(ctx context.Context, tx *sql.Tx, tenantID, dvrHash string) error {
	q := commodoredb.New(tx)
	if err := q.LockChapterParentStream(ctx, commodoredb.LockChapterParentStreamParams{TenantID: tenantID, DvrHash: dvrHash}); err != nil {
		return err
	}
	return q.LockChapterParentRecording(ctx, commodoredb.LockChapterParentRecordingParams{TenantID: tenantID, DvrHash: dvrHash})
}
