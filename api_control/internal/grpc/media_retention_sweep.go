package grpc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	retentionSweepInterval    = 5 * time.Minute
	retentionSweepBudget      = 4 * time.Minute
	retentionSweepPage        = 200
	retentionSweepCallTimeout = 10 * time.Second
	// retentionTolerance absorbs the time between Commodore's and the media
	// cell's clock reading of one creation.
	retentionTolerance = time.Hour
	nilUUID            = "00000000-0000-0000-0000-000000000000"
)

// unsettledAsset is a finished asset whose retention at its media cell has not
// been confirmed against the customer's choice.
type unsettledAsset struct {
	commodoredb.ListUnsettledRetentionDVRsRow
	kind string // dvr | clip | vod
}

// retentionDecision is what the sweep does with one asset. choiceDays is
// recorded on the row; until is its horizon, invalid for keep forever; push
// says the media cell must be told.
type retentionDecision struct {
	choiceDays sql.NullInt32
	until      sql.NullTime
	push       bool
}

// runRetentionSweep brings the retention of finished assets in line with the
// customer's choice. An asset is due when it was created with an unknown
// retention, when it predates the recorded choice, or when its media cell
// reported a horizon that falls short of the choice (ApplyDVRCatalogSnapshot):
// a cell that does not know the choice applies its own default. Every step is
// idempotent, so replicas may run it at the same time.
func (s *CommodoreServer) runRetentionSweep(ctx context.Context) {
	ticker := time.NewTicker(retentionSweepInterval)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, retentionSweepBudget)
		s.sweepRetentionOnce(passCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// retentionSweepPass remembers what a pass learned, so a plan is read once per
// tenant and an unreachable cell or plan costs one attempt.
type retentionSweepPass struct {
	caps        map[string]int32
	unknownCaps map[string]bool
	deadCells   map[string]bool
}

func newRetentionSweepPass() *retentionSweepPass {
	return &retentionSweepPass{caps: map[string]int32{}, unknownCaps: map[string]bool{}, deadCells: map[string]bool{}}
}

func (s *CommodoreServer) sweepRetentionOnce(ctx context.Context) {
	pass := newRetentionSweepPass()
	queries := commodoredb.New(s.db)
	for _, kind := range []string{"dvr", "clip", "vod"} {
		after := nilUUID
		for ctx.Err() == nil {
			page, err := listUnsettledRetention(ctx, queries, kind, after)
			if err != nil {
				s.logger.WithError(err).WithField("artifact_type", kind).Warn("Retention sweep could not list assets")
				break
			}
			for _, asset := range page {
				after = asset.ID
				if ctx.Err() != nil {
					return
				}
				s.settleRetention(ctx, pass, asset)
			}
			if len(page) < retentionSweepPage {
				break
			}
		}
	}
}

func listUnsettledRetention(ctx context.Context, queries *commodoredb.Queries, kind, after string) ([]unsettledAsset, error) {
	var page []unsettledAsset
	switch kind {
	case "dvr":
		rows, err := queries.ListUnsettledRetentionDVRs(ctx, commodoredb.ListUnsettledRetentionDVRsParams{AfterID: after, PageLimit: retentionSweepPage})
		for _, row := range rows {
			page = append(page, unsettledAsset{row, kind})
		}
		return page, err
	case "clip":
		rows, err := queries.ListUnsettledRetentionClips(ctx, commodoredb.ListUnsettledRetentionClipsParams{AfterID: after, PageLimit: retentionSweepPage})
		for _, row := range rows {
			page = append(page, unsettledAsset{commodoredb.ListUnsettledRetentionDVRsRow(row), kind})
		}
		return page, err
	default:
		rows, err := queries.ListUnsettledRetentionVODs(ctx, commodoredb.ListUnsettledRetentionVODsParams{AfterID: after, PageLimit: retentionSweepPage})
		for _, row := range rows {
			page = append(page, unsettledAsset{commodoredb.ListUnsettledRetentionDVRsRow(row), kind})
		}
		return page, err
	}
}

func (s *CommodoreServer) settleRetention(ctx context.Context, pass *retentionSweepPass, asset unsettledAsset) {
	log := s.logger.WithFields(logging.Fields{
		"tenant_id": asset.TenantID, "artifact_hash": asset.ArtifactHash, "artifact_type": asset.kind,
	})
	decision, err := s.decideRetention(ctx, pass, asset)
	if err != nil {
		log.WithError(err).Warn("Retention sweep could not resolve the customer's choice; the asset stays as it is")
		return
	}
	if decision.push {
		// An asset without a recorded cell is reached over its tenant's route.
		cell := asset.OriginClusterID
		if cell == "" {
			cell = asset.TenantID
		}
		if pass.deadCells[cell] {
			return
		}
		decision.until, err = s.pushRetention(ctx, asset, decision)
		if err != nil {
			if code := failureCode(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
				pass.deadCells[cell] = true
			}
			logFoghornCallFailure(log, err, "Retention sweep could not update the media cell; retrying on the next pass")
			return
		}
	}
	settled, err := settleRetentionRow(ctx, commodoredb.New(s.db), asset, decision)
	switch {
	case err != nil:
		log.WithError(err).Warn("Retention sweep could not record the settled retention")
	case settled && decision.push:
		log.WithFields(logging.Fields{
			"previous_until": asset.RetentionUntil.Time, "retention_until": decision.until.Time, "keep_forever": !decision.until.Valid,
		}).Info("Asset retention brought in line with the customer's choice")
	}
}

// decideRetention compares an asset's horizon with the customer's choice.
func (s *CommodoreServer) decideRetention(ctx context.Context, pass *retentionSweepPass, asset unsettledAsset) (retentionDecision, error) {
	asIs := retentionDecision{choiceDays: asset.RetentionChoiceDays, until: asset.RetentionUntil}

	// A retention the customer set on the asset itself comes before any default.
	if asset.RetentionSource == retentionSourceAsset {
		chosen := asset.RetentionOverrideUntil
		if asset.RetentionUnresolved && chosen.Valid {
			limit, err := s.sweepPlanCap(ctx, pass, asset.TenantID)
			if err != nil {
				return retentionDecision{}, err
			}
			chosen.Time = capRetentionDate(chosen.Time, asset.AnchorAt, limit)
		}
		if asset.RetentionUnresolved || retentionFallsShort(asset.RetentionUntil, chosen) {
			return retentionDecision{until: chosen, push: true}, nil
		}
		return asIs, nil
	}

	days := asset.RetentionChoiceDays
	if !days.Valid {
		if !asset.RetentionUnresolved && asset.kind != "dvr" {
			// Created before the choice was recorded. Such a clip or upload got the
			// customer's choice, except when it could not be read: then it got the
			// substitute.
			substituted, err := s.gotSubstituteRetention(ctx, asset)
			if err != nil {
				return retentionDecision{}, err
			}
			if !substituted {
				return asIs, nil
			}
		}
		limit, err := s.sweepPlanCap(ctx, pass, asset.TenantID)
		if err != nil {
			return retentionDecision{}, err
		}
		resolved, err := s.resolveInitialRetentionWithBound(ctx, retentionTargets[asset.kind], asset.TenantID, asset.StreamID, limit)
		if err != nil {
			return retentionDecision{}, err
		}
		days = sql.NullInt32{Int32: resolved, Valid: true}
	}
	chosen := retentionHorizon(asset.AnchorAt, days.Int32)
	// A horizon nobody chose is replaced by the choice. Any other is only ever
	// extended: a longer one may have been granted deliberately.
	if asset.RetentionUnresolved || retentionFallsShort(asset.RetentionUntil, chosen) {
		return retentionDecision{choiceDays: days, until: chosen, push: true}, nil
	}
	return retentionDecision{choiceDays: days, until: asset.RetentionUntil}, nil
}

var retentionTargets = map[string]commodorepb.MediaRetentionTarget{
	"dvr":  commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR,
	"clip": commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP,
	"vod":  commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD,
}

// retentionHorizon is the end of a retention in days; zero days keep forever.
func retentionHorizon(anchor time.Time, days int32) sql.NullTime {
	return sql.NullTime{Time: anchor.Add(time.Duration(days) * 24 * time.Hour), Valid: days > 0}
}

func retentionFallsShort(current, chosen sql.NullTime) bool {
	if !current.Valid {
		return false
	}
	return !chosen.Valid || current.Time.Add(retentionTolerance).Before(chosen.Time)
}

// gotSubstituteRetention reports whether an asset carries the days that were
// used when the choice could not be read, although the account's default was
// already in force when the asset was created. A default set later does not
// apply to existing assets.
func (s *CommodoreServer) gotSubstituteRetention(ctx context.Context, asset unsettledAsset) (bool, error) {
	if !asset.RetentionUntil.Valid {
		return false, nil
	}
	substitute := asset.AnchorAt.Add(safeFallbackRetentionDays * 24 * time.Hour)
	if asset.RetentionUntil.Time.Sub(substitute).Abs() > retentionTolerance {
		return false, nil
	}
	policy, err := commodoredb.New(s.db).GetTenantMediaRetentionPolicy(ctx, asset.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return asset.kind == "vod", nil // the system keeps uploads forever
	}
	if err != nil {
		return false, err
	}
	return policy.UpdatedAt.Valid && !policy.UpdatedAt.Time.After(asset.AnchorAt), nil
}

func (s *CommodoreServer) sweepPlanCap(ctx context.Context, pass *retentionSweepPass, tenantID string) (int32, error) {
	if limit, ok := pass.caps[tenantID]; ok {
		return limit, nil
	}
	if pass.unknownCaps[tenantID] {
		return 0, errors.New("plan retention cap unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, retentionSweepCallTimeout)
	defer cancel()
	limit, err := s.planRetentionCap(callCtx, tenantID)
	if err != nil {
		pass.unknownCaps[tenantID] = true
		return 0, err
	}
	pass.caps[tenantID] = limit
	return limit, nil
}

// pushRetention sets the horizon at the asset's origin cell, which carries it to
// a recording's chapters, and returns the horizon the cell applied. A recording
// is counted from the end its cell recorded; a cell without one gets the date.
func (s *CommodoreServer) pushRetention(ctx context.Context, asset unsettledAsset, decision retentionDecision) (sql.NullTime, error) {
	callCtx, cancel := context.WithTimeout(ctx, retentionSweepCallTimeout)
	defer cancel()
	client, err := s.resolveFoghornForArtifact(callCtx, asset.TenantID, asset.OriginClusterID)
	if err != nil {
		return sql.NullTime{}, err
	}
	dated := func() *foghornpb.OverrideArtifactRetentionRequest {
		return &foghornpb.OverrideArtifactRetentionRequest{
			TenantId: asset.TenantID, DvrHash: asset.ArtifactHash, ArtifactType: asset.kind,
			RetentionUntil: timestamppb.New(decision.until.Time),
		}
	}
	anchored := &foghornpb.OverrideArtifactRetentionRequest{
		TenantId: asset.TenantID, DvrHash: asset.ArtifactHash, ArtifactType: asset.kind,
		AnchorToEndedAt: true, RetentionDays: decision.choiceDays.Int32, // zero days: keep forever
	}
	fromEnd := asset.kind == "dvr" && decision.choiceDays.Int32 > 0
	req := anchored
	if decision.until.Valid && !fromEnd {
		req = dated()
	}
	resp, _, err := client.OverrideArtifactRetention(callCtx, req)
	if fromEnd && failureCode(err) == codes.FailedPrecondition {
		resp, _, err = client.OverrideArtifactRetention(callCtx, dated())
	}
	if err != nil || resp.GetRetentionUntil() == nil {
		return sql.NullTime{}, err
	}
	return sql.NullTime{Time: resp.GetRetentionUntil().AsTime(), Valid: true}, nil
}

// settleRetentionRow records the outcome unless the customer changed the asset's
// retention meanwhile. In that case the row is reopened when the cell was
// written, so the next pass applies the customer's value again.
func settleRetentionRow(ctx context.Context, queries *commodoredb.Queries, asset unsettledAsset, decision retentionDecision) (bool, error) {
	params := commodoredb.SettleRetentionDVRsParams{
		ChoiceDays: decision.choiceDays, RetentionUntil: decision.until, ID: asset.ID, TenantID: asset.TenantID,
		RetentionSource: asset.RetentionSource, OverrideUntil: asset.RetentionOverrideUntil, Pushed: decision.push,
	}
	reopen := commodoredb.ReopenRetentionDVRsParams{ID: asset.ID, TenantID: asset.TenantID}
	var (
		affected int64
		err      error
	)
	switch asset.kind {
	case "dvr":
		affected, err = queries.SettleRetentionDVRs(ctx, params)
	case "clip":
		affected, err = queries.SettleRetentionClips(ctx, commodoredb.SettleRetentionClipsParams(params))
	default:
		affected, err = queries.SettleRetentionVODs(ctx, commodoredb.SettleRetentionVODsParams(params))
	}
	if err != nil || affected > 0 || !decision.push {
		return affected > 0, err
	}
	switch asset.kind {
	case "dvr":
		err = queries.ReopenRetentionDVRs(ctx, reopen)
	case "clip":
		err = queries.ReopenRetentionClips(ctx, commodoredb.ReopenRetentionClipsParams(reopen))
	default:
		err = queries.ReopenRetentionVODs(ctx, commodoredb.ReopenRetentionVODsParams(reopen))
	}
	return false, err
}
