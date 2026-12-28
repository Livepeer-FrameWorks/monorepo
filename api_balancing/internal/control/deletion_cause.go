package control

import (
	"context"
	"database/sql"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// DeletionCauseRetention and DeletionCauseOther are the recorded reasons for a
// deletion. An artifact without one has an unknown cause, and its media stays.
const (
	DeletionCauseRetention = "retention"
	DeletionCauseOther     = "other"
)

// ProvenRecording is a recording and what it proves about one of its chapters.
type ProvenRecording struct {
	foghorndb.ListRecordingsOfStreamRow
	Chapter ProvenChapter
}

// ChapterRecordings finds the recording a chapter belongs to from the chapter's
// ID, which holds after the chapter's row is gone. It reads each stream once.
type ChapterRecordings struct {
	conn    foghorndb.DBTX
	streams map[[2]string]map[string]ProvenRecording
}

func NewChapterRecordings(conn foghorndb.DBTX) *ChapterRecordings {
	return &ChapterRecordings{conn: conn, streams: make(map[[2]string]map[string]ProvenRecording)}
}

// Of reports false when the chapter's ID follows from no recording of its stream.
func (r *ChapterRecordings) Of(ctx context.Context, tenantID, stream, chapterID string) (ProvenRecording, bool, error) {
	key := [2]string{tenantID, stream}
	proven, read := r.streams[key]
	if !read {
		recordings, err := foghorndb.New(r.conn).ListRecordingsOfStream(ctx, foghorndb.ListRecordingsOfStreamParams{TenantID: tenantID, StreamInternalName: stream})
		if err != nil {
			return ProvenRecording{}, false, err
		}
		proven = make(map[string]ProvenRecording)
		for _, recording := range recordings {
			chapters, err := RecordingChapterIDs(ctx, r.conn, recording.ArtifactHash)
			if err != nil {
				return ProvenRecording{}, false, err
			}
			for id, chapter := range chapters {
				proven[id] = ProvenRecording{ListRecordingsOfStreamRow: recording, Chapter: chapter}
			}
		}
		r.streams[key] = proven
	}
	recording, ok := proven[chapterID]
	return recording, ok, nil
}

const unattributedDeletionPage = 500

// ClassifyDeletedArtifacts records why artifacts were deleted that carry no
// cause, for one tenant or, with an empty tenantID, for the cell. It returns the
// ones nothing accounts for: they keep no cause and their media stays.
//
// A chapter is never deleted by request on its own, so it takes the cause of its
// recording. While the recording is still there, only the chapter's own horizon
// can have ended it.
func ClassifyDeletedArtifacts(ctx context.Context, conn *sql.DB, tenantID string) ([]foghorndb.ListUnattributedDeletionsRow, error) {
	q := foghorndb.New(conn)
	if _, err := q.ClassifyDeletedArtifacts(ctx, tenantID); err != nil {
		return nil, err
	}
	recordings := NewChapterRecordings(conn)
	var unattributed []foghorndb.ListUnattributedDeletionsRow
	for after := ""; ; {
		page, err := q.ListUnattributedDeletions(ctx, foghorndb.ListUnattributedDeletionsParams{TenantID: tenantID, AfterHash: after, PageLimit: unattributedDeletionPage})
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			after = row.ArtifactHash
			cause := ""
			if row.OriginType == "dvr_chapter" {
				recordingStatus, recordingCause := row.RecordingStatus, row.RecordingCause
				if row.RecordingHash == "" {
					recording, _, err := recordings.Of(ctx, row.TenantID, row.StreamInternalName, row.ChapterID)
					if err != nil {
						return nil, err
					}
					recordingStatus, recordingCause = recording.Status, recording.DeletionCause
				}
				switch {
				case recordingStatus == "deleted":
					cause = recordingCause
				case recordingStatus != "" && row.HorizonPassed:
					cause = DeletionCauseRetention
				}
			}
			if cause == "" {
				unattributed = append(unattributed, row)
				continue
			}
			if err := q.SetUnattributedDeletionCause(ctx, foghorndb.SetUnattributedDeletionCauseParams{DeletionCause: cause, TenantID: row.TenantID, ArtifactHash: row.ArtifactHash}); err != nil {
				return nil, err
			}
		}
		if len(page) < unattributedDeletionPage {
			return unattributed, nil
		}
	}
}
