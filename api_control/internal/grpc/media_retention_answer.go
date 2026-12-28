package grpc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxRetentionQuestions = 200

// ResolveMediaRetention answers until when a tenant's finished assets are to be
// kept. An asset whose choice or plan cannot be read is answered as unknown.
func (s *CommodoreServer) ResolveMediaRetention(ctx context.Context, req *commodorepb.ResolveMediaRetentionRequest) (*commodorepb.ResolveMediaRetentionResponse, error) {
	if err := requireServiceAuthentication(ctx, "ResolveMediaRetention"); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	if tenantID == "" || len(req.GetAssets()) > maxRetentionQuestions {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and at most 200 assets are required")
	}
	rows, err := s.retentionChoiceRows(ctx, tenantID, req.GetAssets())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read retention choices: %v", err)
	}
	pass := newRetentionSweepPass()
	resp := &commodorepb.ResolveMediaRetentionResponse{}
	for _, question := range req.GetAssets() {
		answer := &commodorepb.MediaRetentionAnswer{ArtifactHash: question.GetArtifactHash()}
		decision, err := s.answerRetention(ctx, pass, tenantID, question, rows)
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_id": tenantID, "artifact_hash": question.GetArtifactHash(), "artifact_type": question.GetArtifactType(),
			}).Warn("Retention of an asset is unknown; its cell keeps it")
		} else {
			answer.Known = true
			if decision.until.Valid {
				answer.RetentionUntil = timestamppb.New(decision.until.Time)
			}
		}
		resp.Answers = append(resp.Answers, answer)
	}
	return resp, nil
}

// retentionSubject names the catalog row whose choice applies to an asset: a
// chapter's is its recording's.
func retentionSubject(q *commodorepb.MediaRetentionQuestion) (kind, hash string) {
	if q.GetArtifactType() == "chapter" {
		return "dvr", q.GetRecordingHash()
	}
	return q.GetArtifactType(), q.GetArtifactHash()
}

func (s *CommodoreServer) retentionChoiceRows(ctx context.Context, tenantID string, questions []*commodorepb.MediaRetentionQuestion) (map[string]unsettledAsset, error) {
	hashes := map[string][]string{}
	for _, question := range questions {
		kind, hash := retentionSubject(question)
		if hash != "" {
			hashes[kind] = append(hashes[kind], hash)
		}
	}
	queries, found := commodoredb.New(s.db), map[string]unsettledAsset{}
	if len(hashes["dvr"]) > 0 {
		rows, err := queries.ListRetentionChoiceDVRs(ctx, commodoredb.ListRetentionChoiceDVRsParams{TenantID: tenantID, ArtifactHashes: hashes["dvr"]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			found["dvr:"+row.ArtifactHash] = unsettledAsset{commodoredb.ListUnsettledRetentionDVRsRow(row), "dvr"}
		}
	}
	if len(hashes["clip"]) > 0 {
		rows, err := queries.ListRetentionChoiceClips(ctx, commodoredb.ListRetentionChoiceClipsParams{TenantID: tenantID, ArtifactHashes: hashes["clip"]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			found["clip:"+row.ArtifactHash] = unsettledAsset{commodoredb.ListUnsettledRetentionDVRsRow(row), "clip"}
		}
	}
	if len(hashes["vod"]) > 0 {
		rows, err := queries.ListRetentionChoiceVODs(ctx, commodoredb.ListRetentionChoiceVODsParams{TenantID: tenantID, ArtifactHashes: hashes["vod"]})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			found["vod:"+row.ArtifactHash] = unsettledAsset{commodoredb.ListUnsettledRetentionDVRsRow(row), "vod"}
		}
	}
	return found, nil
}

func (s *CommodoreServer) answerRetention(ctx context.Context, pass *retentionSweepPass, tenantID string, question *commodorepb.MediaRetentionQuestion, rows map[string]unsettledAsset) (retentionDecision, error) {
	kind, hash := retentionSubject(question)
	if kind != "dvr" && kind != "clip" && kind != "vod" {
		return retentionDecision{}, errors.New("unsupported artifact type")
	}
	if question.GetAnchorAt() == nil {
		return retentionDecision{}, errors.New("the time its retention counts from is not recorded")
	}
	anchor, until := question.GetAnchorAt().AsTime(), sql.NullTime{}
	if question.GetRetentionUntil() != nil {
		until = sql.NullTime{Time: question.GetRetentionUntil().AsTime(), Valid: true}
	}
	asset, registered := rows[kind+":"+hash]
	if registered {
		asset.AnchorAt, asset.RetentionUntil = anchor, until
		return s.decideRetention(ctx, pass, asset)
	}

	// The catalog entry is gone with the choice made for this asset. Only the
	// substitute of thirty days can have replaced a choice, so any other horizon
	// was chosen. The day of tolerance covers a chapter counted from its own end.
	substitute := anchor.Add(safeFallbackRetentionDays * 24 * time.Hour)
	if !until.Valid || until.Time.Sub(substitute).Abs() > 24*time.Hour {
		return retentionDecision{until: until}, nil
	}
	asset = unsettledAsset{kind: kind}
	asset.TenantID, asset.ArtifactHash, asset.AnchorAt, asset.RetentionUntil = tenantID, hash, anchor, until
	if kind != "vod" && question.GetStreamInternalName() != "" {
		streamID, err := commodoredb.New(s.db).GetStreamIDForDVRRegistration(ctx, commodoredb.GetStreamIDForDVRRegistrationParams{
			InternalName: question.GetStreamInternalName(), TenantID: tenantID,
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return retentionDecision{}, err
		}
		asset.StreamID = streamID
	}
	// The plan only shortens a choice: without a longer one it need not be read,
	// so media of a closed account does not wait for billing.
	uncapped, err := s.resolveInitialRetentionWithBound(ctx, retentionTargets[kind], tenantID, asset.StreamID, 0)
	if err != nil {
		return retentionDecision{}, err
	}
	if !retentionFallsShort(until, retentionHorizon(anchor, uncapped)) {
		return retentionDecision{until: until}, nil
	}
	return s.decideRetention(ctx, pass, asset)
}
