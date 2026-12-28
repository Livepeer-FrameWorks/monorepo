package control

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// ProvenChapter is a chapter whose ID follows from its recording and start.
type ProvenChapter struct {
	ChapterID       string
	Mode            string
	IntervalSeconds int32
	StartMs, EndMs  int64
}

// RecordingChapterIDs derives the ID of every chapter a recording can have. A
// chapter ID is a hash of the recording, the chapter policy and the start time,
// so a match proves that a chapter belongs to the recording after its chapter
// row is gone. The result is empty when the recording kept no chapters.
func RecordingChapterIDs(ctx context.Context, conn foghorndb.DBTX, recordingHash string) (map[string]ProvenChapter, error) {
	policy, ok, err := readDVRChapterPolicy(ctx, conn, recordingHash)
	if err != nil || !ok {
		return nil, err
	}
	media, err := foghorndb.New(conn).GetDVRRecordedMediaEnd(ctx, recordingHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	interval := policy.EffectiveIntervalSeconds()
	intervalMs := int64(interval) * 1000
	first := policy.StartedAtMs
	if policy.Mode == ChapterModeFixedInterval {
		first = (policy.StartedAtMs / intervalMs) * intervalMs
	}
	// The writer's end bounds the last chapter; media can end after it when the
	// two clocks differ.
	end := max(policy.EndedAtMs, media.MediaEndMs)
	chapters := make(map[string]ProvenChapter)
	for start := first; start < end; start += intervalMs {
		id := BuildChapterID(recordingHash, policy.Mode, interval, start)
		chapters[id] = ProvenChapter{ChapterID: id, Mode: policy.Mode, IntervalSeconds: interval, StartMs: start, EndMs: min(start+intervalMs, end)}
	}
	return chapters, nil
}
