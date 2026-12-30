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
	return provenChapters(recordingHash, policy, media.MediaEndMs), nil
}

// provenChapters lists the chapters of a recording with the range its chapter
// rows had: the stop truncates the last one at the recording's end
// (CloseTerminalChapterTx). Media can end after that end when the two clocks
// differ, so the chapters reach to the media's end, and one that starts after
// the recording's end runs to the media's end.
func provenChapters(recordingHash string, policy DVRChapterPolicy, mediaEndMs int64) map[string]ProvenChapter {
	interval := policy.EffectiveIntervalSeconds()
	intervalMs := int64(interval) * 1000
	first := policy.StartedAtMs
	if policy.Mode == ChapterModeFixedInterval {
		first = (policy.StartedAtMs / intervalMs) * intervalMs
	}
	end := max(policy.EndedAtMs, mediaEndMs)
	chapters := make(map[string]ProvenChapter)
	for start := first; start < end; start += intervalMs {
		id := BuildChapterID(recordingHash, policy.Mode, interval, start)
		chapterEnd := min(start+intervalMs, end)
		if policy.EndedAtMs > start {
			chapterEnd = min(start+intervalMs, policy.EndedAtMs)
		}
		chapters[id] = ProvenChapter{ChapterID: id, Mode: policy.Mode, IntervalSeconds: interval, StartMs: start, EndMs: chapterEnd}
	}
	return chapters
}
