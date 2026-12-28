package jobs

import (
	"context"
	"database/sql"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	retentionChoiceTimeout = 30 * time.Second
	// retentionChoicePage is the most assets Commodore answers for in one call.
	retentionChoicePage = 200
)

// RetentionChoices answers until when a tenant's media is to be kept. Commodore
// owns that choice.
type RetentionChoices interface {
	ResolveMediaRetention(ctx context.Context, req *commodorepb.ResolveMediaRetentionRequest) (*commodorepb.ResolveMediaRetentionResponse, error)
}

type retentionQuestion struct {
	hash, tenantID, artifactType, recordingHash, stream string
	anchorAt, until                                     sql.NullTime
}

// askRetentionChoices returns the horizons Commodore confirmed, by artifact
// hash; an invalid time is keep forever. An asset that is missing from the
// result has an unknown choice and must stay. A tenant Commodore cannot answer
// for does not hold up another.
func askRetentionChoices(ctx context.Context, choices RetentionChoices, logger logging.Logger, questions []retentionQuestion) map[string]sql.NullTime {
	confirmed := make(map[string]sql.NullTime, len(questions))
	if choices == nil {
		return confirmed
	}
	byTenant := make(map[string][]*commodorepb.MediaRetentionQuestion)
	for _, q := range questions {
		byTenant[q.tenantID] = append(byTenant[q.tenantID], &commodorepb.MediaRetentionQuestion{
			ArtifactHash: q.hash, ArtifactType: q.artifactType, RecordingHash: q.recordingHash, StreamInternalName: q.stream,
			AnchorAt: nullTimestamp(q.anchorAt), RetentionUntil: nullTimestamp(q.until),
		})
	}
	for tenantID, assets := range byTenant {
		callCtx, cancel := context.WithTimeout(ctx, retentionChoiceTimeout)
		resp, err := choices.ResolveMediaRetention(callCtx, &commodorepb.ResolveMediaRetentionRequest{TenantId: tenantID, Assets: assets})
		cancel()
		if err != nil {
			logger.WithError(err).WithFields(logging.Fields{"tenant_id": tenantID, "assets": len(assets)}).
				Warn("The customer's retention choice could not be read; the media stays")
			continue
		}
		for _, answer := range resp.GetAnswers() {
			if !answer.GetKnown() {
				continue
			}
			until := sql.NullTime{}
			if answer.GetRetentionUntil() != nil {
				until = sql.NullTime{Time: answer.GetRetentionUntil().AsTime(), Valid: true}
			}
			confirmed[answer.GetArtifactHash()] = until
		}
	}
	return confirmed
}

func nullTimestamp(t sql.NullTime) *timestamppb.Timestamp {
	if !t.Valid {
		return nil
	}
	return timestamppb.New(t.Time)
}
