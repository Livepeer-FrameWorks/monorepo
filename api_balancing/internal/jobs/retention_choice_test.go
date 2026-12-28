package jobs

import (
	"context"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// retentionChoiceFake answers each question the way Commodore would.
type retentionChoiceFake func(tenantID string, q *commodorepb.MediaRetentionQuestion) (*commodorepb.MediaRetentionAnswer, error)

func (f retentionChoiceFake) ResolveMediaRetention(_ context.Context, req *commodorepb.ResolveMediaRetentionRequest) (*commodorepb.ResolveMediaRetentionResponse, error) {
	resp := &commodorepb.ResolveMediaRetentionResponse{}
	for _, q := range req.GetAssets() {
		answer, err := f(req.GetTenantId(), q)
		if err != nil {
			return nil, err
		}
		answer.ArtifactHash = q.GetArtifactHash()
		resp.Answers = append(resp.Answers, answer)
	}
	return resp, nil
}

func confirmHorizon(_ string, q *commodorepb.MediaRetentionQuestion) (*commodorepb.MediaRetentionAnswer, error) {
	return &commodorepb.MediaRetentionAnswer{Known: true, RetentionUntil: q.GetRetentionUntil()}, nil
}
