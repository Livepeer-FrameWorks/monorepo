package jobs

import (
	"context"
	"database/sql"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// RetentionMismatch is media whose horizon is not the one the customer chose.
type RetentionMismatch struct {
	foghorndb.ListRetentionAuditRow
	ChosenUntil sql.NullTime // invalid with Known = keep forever
	Known       bool         // false: Commodore could not tell the choice
}

// AuditRetention compares one page of this cell's media with the customers'
// choices and changes nothing. An empty tenantID reads every tenant. next is
// empty on the last page. Commodore only corrects a horizon that falls short or
// that nobody chose, so a longer one that was granted is no mismatch.
func AuditRetention(ctx context.Context, db *sql.DB, choices RetentionChoices, logger logging.Logger, tenantID, afterHash string) (found []RetentionMismatch, checked int, next string, err error) {
	rows, err := foghorndb.New(db).ListRetentionAudit(ctx, foghorndb.ListRetentionAuditParams{TenantID: tenantID, AfterHash: afterHash, PageLimit: retentionChoicePage})
	if err != nil {
		return nil, 0, "", err
	}
	questions := make([]retentionQuestion, 0, len(rows))
	for _, row := range rows {
		anchor := row.CreatedAt
		switch {
		case row.ArtifactType == "chapter":
			anchor = row.RecordingEndedAt
		case row.ArtifactType == "dvr" && row.EndedAt.Valid:
			anchor = row.EndedAt
		}
		questions = append(questions, retentionQuestion{
			hash: row.ArtifactHash, tenantID: row.TenantID, artifactType: row.ArtifactType, recordingHash: row.RecordingHash,
			stream: row.StreamInternalName, anchorAt: anchor, until: sql.NullTime{Time: row.RetentionUntil, Valid: true},
		})
	}
	confirmed := askRetentionChoices(ctx, choices, logger, questions)
	for _, row := range rows {
		until, known := confirmed[row.ArtifactHash]
		if !known || !until.Valid || !until.Time.Equal(row.RetentionUntil) {
			found = append(found, RetentionMismatch{ListRetentionAuditRow: row, ChosenUntil: until, Known: known})
		}
	}
	if len(rows) == retentionChoicePage {
		next = rows[len(rows)-1].ArtifactHash
	}
	return found, len(rows), next, nil
}
