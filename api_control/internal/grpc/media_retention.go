package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Customer-tunable media retention. Persistence:
//   - commodore.tenant_media_retention_policies — one row per tenant, one
//     column per asset class (default_vod/dvr/clip_retention_days).
//   - commodore.streams.{dvr,clip}_retention_days_override — per-stream.
//   - commodore.{dvr_recordings,clips,vod_assets}.{retention_override_days,
//     retention_override_until,retention_source} — per-asset.
//
// Resolution cascade at artifact create / DVR registration:
//   per-asset override → per-stream override (DVR/clip only) →
//     per-class tenant default → system default (VOD: keep forever,
//     DVR/clip: 30d) → tier cap (0 = no cap, paid; Free has a finite cap).
//
// The resolved value is snapshotted onto the artifact at create time so the
// horizon is stable even if the tenant's plan changes later. UpdateAsset /
// ResetAsset rewrite an existing artifact's snapshot.

const (
	// safeFallbackRetentionDays is the Free-equivalent cap shown and enforced
	// on settings while the tier cap is unknown. It never becomes the
	// retention of an artifact: resolving one fails without the tier cap.
	safeFallbackRetentionDays = 30

	retentionSourceTenant = "tenant_default"
	retentionSourceStream = "per_stream_override"
	retentionSourceAsset  = "per_asset_override"
	retentionSourceTier   = "tier_entitlement"

	eventRetentionPolicyChanged   = "media.retention_policy.changed"
	eventRetentionOverrideApplied = "media.retention.override_applied"
	eventRetentionOverrideReset   = "media.retention.override_reset"
)

func requireRetentionManagement(ctx context.Context, tenantID string) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	if ctxkeys.GetAuthType(ctx) == "api_token" && !hasDelegatedPermission(ctxkeys.GetPermissions(ctx), "billing:write") {
		return status.Error(codes.PermissionDenied, "billing management access denied")
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID:           ctxkeys.GetUserID(ctx),
		TenantID:         ctxkeys.GetTenantID(ctx),
		Role:             ctxkeys.GetRole(ctx),
		Permissions:      ctxkeys.GetPermissions(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, authz.ActionManageBilling, authz.Resource{OwnerTenantID: tenantID})
	if !decision.Allow {
		return status.Error(codes.PermissionDenied, "billing management access denied")
	}
	return nil
}

// fetchEntitlementBound returns the tenant's tier cap from Purser. 0 means
// "no cap" (paid-tier baseline). Falls back to safeFallbackRetentionDays when
// Purser is unreachable so we don't accidentally retain forever on an
// unknown plan.
func (s *CommodoreServer) fetchEntitlementBound(ctx context.Context, tenantID string) (int32, error) {
	if s.purserClient == nil {
		return safeFallbackRetentionDays, nil
	}
	bs, err := s.purserClient.GetTenantBillingStatus(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	if bs == nil {
		return safeFallbackRetentionDays, nil
	}
	return bs.GetRecordingRetentionDays(), nil
}

// systemRetentionDefault returns the per-class system default. 0 = keep
// forever (paid-tier VOD baseline); 30 = DVR/clip (live recordings are
// ephemeral by nature). Tier cap clamps this at resolve time on Free.
func systemRetentionDefault(target commodorepb.MediaRetentionTarget) int32 {
	switch target {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD:
		return 0
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR,
		commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		return 30
	}
	return 30
}

// perClassColumn maps a retention target to the tenant-policy column. ""
// for UNSPECIFIED.
func perClassColumn(target commodorepb.MediaRetentionTarget) string {
	switch target {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD:
		return "default_vod_retention_days"
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR:
		return "default_dvr_retention_days"
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		return "default_clip_retention_days"
	}
	return ""
}

// streamOverrideColumn maps a retention target to the streams column for
// per-stream overrides. "" for VOD (uploads aren't stream-bound).
func streamOverrideColumn(target commodorepb.MediaRetentionTarget) string {
	switch target {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR:
		return "dvr_retention_days_override"
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		return "clip_retention_days_override"
	}
	return ""
}

// readTenantPerClassDefault returns the tenant's default for a specific
// asset class. (0, false, nil) when the column is NULL or no policy row.
func (s *CommodoreServer) readTenantPerClassDefault(ctx context.Context, tenantID string, target commodorepb.MediaRetentionTarget) (days int32, set bool, err error) {
	if perClassColumn(target) == "" {
		return 0, false, nil
	}
	row, queryErr := commodoredb.New(s.db).GetTenantMediaRetentionPolicy(ctx, tenantID)
	if errors.Is(queryErr, sql.ErrNoRows) {
		return 0, false, nil
	}
	if queryErr != nil {
		return 0, false, queryErr
	}
	var value sql.NullInt32
	switch target {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD:
		value = row.DefaultVodRetentionDays
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR:
		value = row.DefaultDvrRetentionDays
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		value = row.DefaultClipRetentionDays
	}
	if !value.Valid {
		return 0, false, nil
	}
	return value.Int32, true, nil
}

// readStreamRetentionOverride returns the per-stream override for DVR or
// clip retention. (0, false, nil) for streams without an override, for VOD,
// when streamID is empty, or when tenantID is empty.
//
// tenantID is required — the lookup is tenant-scoped (repo invariant:
// every DB query filters by tenant_id).
func (s *CommodoreServer) readStreamRetentionOverride(ctx context.Context, tenantID, streamID string, target commodorepb.MediaRetentionTarget) (days int32, set bool, err error) {
	if streamID == "" || tenantID == "" {
		return 0, false, nil
	}
	if streamOverrideColumn(target) == "" {
		return 0, false, nil
	}
	row, queryErr := commodoredb.New(s.db).GetStreamRetentionOverrides(ctx, commodoredb.GetStreamRetentionOverridesParams{
		StreamID: streamID,
		TenantID: tenantID,
	})
	if errors.Is(queryErr, sql.ErrNoRows) {
		return 0, false, nil
	}
	if queryErr != nil {
		return 0, false, queryErr
	}
	value := row.DvrRetentionDaysOverride
	if target == commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP {
		value = row.ClipRetentionDaysOverride
	}
	if !value.Valid {
		return 0, false, nil
	}
	return value.Int32, true, nil
}

// resolveInitialRetention computes the retention days for a brand-new
// artifact of the given class. Cascade:
//
//  1. per-stream override (DVR/clip only).
//  2. per-class tenant default.
//  3. per-class system default (VOD: 0/forever, DVR/clip: 30).
//
// The tier cap (Purser.recording_retention_days; 0 = no cap) clamps the
// resolved value; without it the retention is unknown and this fails, since a
// substitute would delete media the customer chose to keep. Returns int32
// days; 0 means "keep forever" (artifact retention_until written as NULL).
func (s *CommodoreServer) resolveInitialRetention(ctx context.Context, target commodorepb.MediaRetentionTarget, tenantID, streamID string) (int32, error) {
	limit, err := s.planRetentionCap(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	return s.resolveInitialRetentionWithBound(ctx, target, tenantID, streamID, limit)
}

// creationRetentionTimeout bounds the plan lookup while an asset waits to be
// created.
const creationRetentionTimeout = 2 * time.Second

// retentionAtCreation resolves the retention of an asset being created. nil
// means it is unknown: the asset is created all the same, without an expiry its
// creator could not prove, and the retention sweep settles it once the choice
// and the plan can be read.
func (s *CommodoreServer) retentionAtCreation(ctx context.Context, target commodorepb.MediaRetentionTarget, tenantID, streamID string) *int32 {
	ctx, cancel := context.WithTimeout(clients.WithSingleAttempt(ctx), creationRetentionTimeout)
	defer cancel()
	days, err := s.resolveInitialRetention(ctx, target, tenantID, streamID)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id": tenantID, "stream_id": streamID, "target": target.String(),
		}).Warn("Retention could not be resolved; creating the asset with an unknown retention")
		return nil
	}
	return &days
}

func nullableDays(days *int32) sql.NullInt32 {
	if days == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: *days, Valid: true}
}

// planRetentionCap returns the longest retention the tenant's plan allows in
// days; 0 is no limit. It fails when billing does not answer.
func (s *CommodoreServer) planRetentionCap(ctx context.Context, tenantID string) (int32, error) {
	if s.purserClient == nil {
		return 0, errors.New("plan retention cap unavailable: billing is not configured")
	}
	billing, err := s.purserClient.GetTenantBillingStatus(ctx, tenantID)
	if err != nil {
		return 0, fmt.Errorf("plan retention cap: %w", err)
	}
	return max(billing.GetRecordingRetentionDays(), 0), nil
}

// clipExpiryDate is the date the customer asked a clip to expire on, held to
// the plan's cap. known is false when the cap could not be read; the date then
// stands and the retention sweep holds it to the cap.
func (s *CommodoreServer) clipExpiryDate(ctx context.Context, tenantID string, requested, now time.Time) (until time.Time, known bool) {
	ctx, cancel := context.WithTimeout(clients.WithSingleAttempt(ctx), creationRetentionTimeout)
	defer cancel()
	limit, err := s.planRetentionCap(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Plan retention cap unknown; keeping the clip's requested expiry date")
		return requested, false
	}
	return capRetentionDate(requested, now, limit), true
}

func capRetentionDate(until, anchor time.Time, limitDays int32) time.Time {
	if limit := anchor.Add(time.Duration(limitDays) * 24 * time.Hour); limitDays > 0 && until.After(limit) {
		return limit
	}
	return until
}

func (s *CommodoreServer) initialRetentionChoice(ctx context.Context, target commodorepb.MediaRetentionTarget, tenantID, streamID string) (int32, error) {
	days, set, err := s.readStreamRetentionOverride(ctx, tenantID, streamID, target)
	if err != nil {
		return 0, fmt.Errorf("stream override: %w", err)
	}
	if !set {
		days, set, err = s.readTenantPerClassDefault(ctx, tenantID, target)
		if err != nil {
			return 0, fmt.Errorf("tenant per-class default: %w", err)
		}
	}
	if !set {
		days = systemRetentionDefault(target)
	}

	return days, nil
}

// resolveInitialRetentionWithBound uses an already resolved tier bound. Required
// policy reads fail before creation; zero remains an explicit forever choice.
func (s *CommodoreServer) resolveInitialRetentionWithBound(ctx context.Context, target commodorepb.MediaRetentionTarget, tenantID, streamID string, cap int32) (int32, error) {
	if cap < 0 {
		return 0, errors.New("negative retention bound")
	}
	days, err := s.initialRetentionChoice(ctx, target, tenantID, streamID)
	if err != nil {
		return 0, err
	}
	if days < 0 {
		return 0, errors.New("negative retention choice")
	}
	return clampInitialRetention(days, cap), nil
}

func clampInitialRetention(days, cap int32) int32 {
	if cap > 0 {
		// 0 = forever must be clamped to the cap; anything above the cap too.
		if days <= 0 || days > cap {
			days = cap
		}
	}
	return days
}

// resolveTenantPerClassEffective returns the effective retention the
// cascade would yield for a hypothetical new artifact of `target`, given
// only tenant-level inputs (no per-stream, no per-asset). Used by
// GetMediaRetentionPolicy.
func resolveTenantPerClassEffective(target commodorepb.MediaRetentionTarget, days int32, set bool, cap int32) int32 {
	if !set {
		days = systemRetentionDefault(target)
	}
	if cap > 0 {
		if days <= 0 || days > cap {
			days = cap
		}
	}
	return days
}

func daysUntil(t time.Time) int32 {
	days := int32((time.Until(t) + 24*time.Hour - 1) / (24 * time.Hour))
	if days < 0 {
		return 0
	}
	return days
}

func (s *CommodoreServer) restoreFoghornRetention(ctx context.Context, client *foghornclient.GRPCClient, tenantID string, target *assetRetentionTarget, previous sql.NullTime) {
	if !previous.Valid {
		s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"artifact_hash": target.hash,
			"artifact_type": target.artifactType,
		}).Error("Cannot roll back Foghorn retention after Commodore write failure: previous retention_until was NULL")
		return
	}
	if _, _, err := client.OverrideArtifactRetention(ctx, &foghornpb.OverrideArtifactRetentionRequest{
		TenantId:       tenantID,
		DvrHash:        target.hash,
		ArtifactType:   target.artifactType,
		RetentionUntil: timestamppb.New(previous.Time),
	}); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"artifact_hash": target.hash,
			"artifact_type": target.artifactType,
		}).Error("Failed to roll back Foghorn retention after Commodore write failure")
	}
}

func foghornRetentionError(err error, operation string) error {
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.NotFound, codes.PermissionDenied:
			return err
		case codes.FailedPrecondition:
			return status.Error(codes.InvalidArgument, st.Message())
		}
	}
	return status.Errorf(codes.Internal, "%s failed: %v", operation, err)
}

// GetMediaRetentionPolicy returns the tenant's per-class defaults and the
// effective horizons the cascade resolves to today for a hypothetical new
// artifact of each class (without per-stream context).
func (s *CommodoreServer) GetMediaRetentionPolicy(ctx context.Context, req *commodorepb.GetMediaRetentionPolicyRequest) (*commodorepb.GetMediaRetentionPolicyResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if t := req.GetTenantId(); t != "" && t != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	bound, bErr := s.fetchEntitlementBound(ctx, tenantID)
	if bErr != nil {
		s.logger.WithError(bErr).Warn("Purser bound lookup failed; serving with fallback cap")
		bound = safeFallbackRetentionDays
	}

	row, queryErr := commodoredb.New(s.db).GetTenantMediaRetentionPolicy(ctx, tenantID)
	if queryErr != nil && !errors.Is(queryErr, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "policy lookup failed: %v", queryErr)
	}
	vodDays := row.DefaultVodRetentionDays
	dvrDays := row.DefaultDvrRetentionDays
	clipDays := row.DefaultClipRetentionDays

	resp := &commodorepb.GetMediaRetentionPolicyResponse{
		Bounds:                    &commodorepb.MediaRetentionBounds{MaxRecordingRetentionDays: bound},
		EffectiveKeepVodOriginals: !row.KeepVodOriginals.Valid || row.KeepVodOriginals.Bool,
		EffectiveVodRetentionDays: resolveTenantPerClassEffective(
			commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD, vodDays.Int32, vodDays.Valid, bound),
		EffectiveDvrRetentionDays: resolveTenantPerClassEffective(
			commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR, dvrDays.Int32, dvrDays.Valid, bound),
		EffectiveClipRetentionDays: resolveTenantPerClassEffective(
			commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP, clipDays.Int32, clipDays.Valid, bound),
		UpdatedBy: row.UpdatedBy,
	}
	if row.KeepVodOriginals.Valid {
		keep := row.KeepVodOriginals.Bool
		resp.KeepVodOriginals = &keep
	}
	if vodDays.Valid {
		v := vodDays.Int32
		resp.DefaultVodRetentionDays = &v
	}
	if dvrDays.Valid {
		v := dvrDays.Int32
		resp.DefaultDvrRetentionDays = &v
	}
	if clipDays.Valid {
		v := clipDays.Int32
		resp.DefaultClipRetentionDays = &v
	}
	if row.UpdatedAt.Valid {
		resp.UpdatedAt = timestamppb.New(row.UpdatedAt.Time)
	}
	return resp, nil
}

// SetMediaRetentionPolicy writes a tenant per-class default. target_type
// must be VOD, DVR, or CLIP. clear=true sets the column to NULL (tenant
// falls back to the per-class system default). Free-tier writes of 0
// ("keep forever") are clamped up to the tier cap; paid-tier writes accept
// any non-negative value.
func (s *CommodoreServer) SetMediaRetentionPolicy(ctx context.Context, req *commodorepb.SetMediaRetentionPolicyRequest) (*commodorepb.SetMediaRetentionPolicyResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if t := req.GetTenantId(); t != "" && t != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if authErr := requireRetentionManagement(ctx, tenantID); authErr != nil {
		return nil, authErr
	}

	target := req.GetTargetType()
	column := perClassColumn(target)
	if column == "" {
		return nil, status.Error(codes.InvalidArgument, "target_type must be VOD, DVR, or CLIP")
	}

	updatedBy := req.GetUpdatedBy()
	if updatedBy == "" {
		updatedBy = userID
	}
	if !globalid.IsUUID(updatedBy) {
		return nil, status.Error(codes.InvalidArgument, "updated_by must be a UUID")
	}

	clear := req.GetClear()
	days := req.GetDays()

	if !clear {
		if days < 0 {
			return nil, status.Error(codes.InvalidArgument, "days must be >= 0 (0 = no auto-expire)")
		}
		bound, bErr := s.fetchEntitlementBound(ctx, tenantID)
		if bErr != nil {
			return nil, status.Errorf(codes.Internal, "entitlement lookup failed: %v", bErr)
		}
		if bound > 0 && days > bound {
			return nil, status.Errorf(codes.InvalidArgument,
				"days=%d exceeds tier cap %d; upgrade your plan to extend retention", days, bound)
		}
		// Free-tier writes of 0 (forever) get clamped to the cap; paid
		// tiers without a cap accept 0 as-is.
		if bound > 0 && days == 0 {
			days = bound
		}
	}

	value := sql.NullInt32{Int32: days, Valid: !clear}
	params := commodoredb.UpsertTenantMediaRetentionPolicyParams{
		TenantID:  tenantID,
		UpdatedBy: updatedBy,
	}
	switch target {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD:
		params.ApplyVod, params.VodDays = true, value
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR:
		params.ApplyDvr, params.DvrDays = true, value
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		params.ApplyClip, params.ClipDays = true, value
	}
	execErr := s.withEventTx(ctx, func(tx *sql.Tx) error {
		if upsertErr := commodoredb.New(tx).UpsertTenantMediaRetentionPolicy(ctx, params); upsertErr != nil {
			return upsertErr
		}
		return s.enqueueEventTx(ctx, tx, s.buildRetentionPolicyEvent(tenantID, userID, column), nil)
	})
	if execErr != nil {
		return nil, status.Errorf(codes.Internal, "policy write failed: %v", execErr)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"target":     target.String(),
		"column":     column,
		"days":       days,
		"clear":      clear,
		"updated_by": updatedBy,
	}).Info("Media retention policy updated")

	policy, err := s.GetMediaRetentionPolicy(ctx, &commodorepb.GetMediaRetentionPolicyRequest{TenantId: tenantID})
	if err != nil {
		return nil, err
	}
	return &commodorepb.SetMediaRetentionPolicyResponse{Policy: policy}, nil
}

// SetStreamRetentionOverrides writes per-stream DVR/clip retention
// overrides. Each pair (override, clear_*_override) governs one column:
// clear takes precedence; otherwise the optional override value writes;
// otherwise the column is left alone.
func (s *CommodoreServer) SetStreamRetentionOverrides(ctx context.Context, req *commodorepb.SetStreamRetentionOverridesRequest) (*commodorepb.SetStreamRetentionOverridesResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if t := req.GetTenantId(); t != "" && t != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if authErr := requireTenantStreamPermission(ctx, "streams:write"); authErr != nil {
		return nil, authErr
	}
	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	if !globalid.IsUUID(streamID) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}

	queries := commodoredb.New(s.db)
	if _, queryErr := queries.GetStreamRetentionOverrides(ctx, commodoredb.GetStreamRetentionOverridesParams{
		StreamID: streamID,
		TenantID: tenantID,
	}); queryErr != nil {
		if errors.Is(queryErr, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "stream not found")
		}
		return nil, status.Errorf(codes.Internal, "stream lookup failed: %v", queryErr)
	}

	bound, bErr := s.fetchEntitlementBound(ctx, tenantID)
	if bErr != nil {
		return nil, status.Errorf(codes.Internal, "entitlement lookup failed: %v", bErr)
	}

	params := commodoredb.UpdateStreamRetentionOverridesParams{
		StreamID: streamID,
		TenantID: tenantID,
	}
	fieldsSet := 0
	add := func(column string, override *int32, clear bool, apply *bool, value *sql.NullInt32) error {
		if clear {
			*apply = true
			fieldsSet++
			return nil
		}
		if override == nil {
			return nil
		}
		v := *override
		if v < 0 {
			return status.Errorf(codes.InvalidArgument, "%s must be >= 0 (0 = no auto-expire)", column)
		}
		if bound > 0 && v > bound {
			return status.Errorf(codes.InvalidArgument,
				"%s=%d exceeds tier cap %d; upgrade your plan to extend retention", column, v, bound)
		}
		if bound > 0 && v == 0 {
			v = bound
		}
		*apply = true
		*value = sql.NullInt32{Valid: true, Int32: v}
		fieldsSet++
		return nil
	}
	if addErr := add("dvr_retention_days_override", req.DvrRetentionDaysOverride, req.GetClearDvrRetentionOverride(), &params.ApplyDvr, &params.DvrDays); addErr != nil {
		return nil, addErr
	}
	if addErr := add("clip_retention_days_override", req.ClipRetentionDaysOverride, req.GetClearClipRetentionOverride(), &params.ApplyClip, &params.ClipDays); addErr != nil {
		return nil, addErr
	}
	if fieldsSet == 0 {
		return nil, status.Error(codes.InvalidArgument, "no override fields set")
	}

	row, execErr := queries.UpdateStreamRetentionOverrides(ctx, params)
	if execErr != nil {
		return nil, status.Errorf(codes.Internal, "stream override write failed: %v", execErr)
	}

	resp := &commodorepb.SetStreamRetentionOverridesResponse{StreamId: streamID}
	if row.DvrRetentionDaysOverride.Valid {
		v := row.DvrRetentionDaysOverride.Int32
		resp.DvrRetentionDaysOverride = &v
	}
	if row.ClipRetentionDaysOverride.Valid {
		v := row.ClipRetentionDaysOverride.Int32
		resp.ClipRetentionDaysOverride = &v
	}
	return resp, nil
}

// assetRetentionTarget bundles the resolution result for a per-asset
// retention operation: which Commodore table to update, which artifact_type
// Foghorn should match against, the canonical hash to key on, and the
// originating cluster (for routing the Foghorn override RPC).
type assetRetentionTarget struct {
	artifactType    string
	hash            string
	originClusterID string
	mediaTarget     commodorepb.MediaRetentionTarget
}

// resolveAssetTarget validates tenant ownership of the asset and returns
// the routing context Foghorn needs.
func (s *CommodoreServer) resolveAssetTarget(ctx context.Context, targetType commodorepb.MediaRetentionTarget, targetID, tenantID string) (*assetRetentionTarget, error) {
	switch targetType {
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR:
		originClusterID, dvrHash, err := s.assertDVRTenant(ctx, targetID, tenantID)
		if err != nil {
			return nil, err
		}
		return &assetRetentionTarget{
			artifactType:    "dvr",
			hash:            dvrHash,
			originClusterID: originClusterID,
			mediaTarget:     targetType,
		}, nil
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP:
		originClusterID, clipHash, err := s.assertClipTenant(ctx, targetID, tenantID)
		if err != nil {
			return nil, err
		}
		return &assetRetentionTarget{
			artifactType:    "clip",
			hash:            clipHash,
			originClusterID: originClusterID,
			mediaTarget:     targetType,
		}, nil
	case commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD:
		originClusterID, vodHash, err := s.assertVodTenant(ctx, targetID, tenantID)
		if err != nil {
			return nil, err
		}
		return &assetRetentionTarget{
			artifactType:    "vod",
			hash:            vodHash,
			originClusterID: originClusterID,
			mediaTarget:     targetType,
		}, nil
	default:
		return nil, status.Error(codes.InvalidArgument, "target_type must be DVR, CLIP, or VOD")
	}
}

// streamIDForAsset returns the source stream_id for an asset, or "" for
// VOD (uploads aren't stream-bound) and orphan rows. Used by reset to feed
// the per-stream override into the cascade.
func (s *CommodoreServer) streamIDForAsset(ctx context.Context, target *assetRetentionTarget, tenantID string) (string, error) {
	queries := commodoredb.New(s.db)
	params := commodoredb.GetDVRRetentionStreamIDParams{ArtifactHash: target.hash, TenantID: tenantID}
	var (
		streamID string
		err      error
	)
	switch target.artifactType {
	case "dvr":
		streamID, err = queries.GetDVRRetentionStreamID(ctx, params)
	case "clip":
		streamID, err = queries.GetClipRetentionStreamID(ctx, commodoredb.GetClipRetentionStreamIDParams(params))
	default:
		return "", nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return streamID, err
}

func (s *CommodoreServer) assertClipTenant(ctx context.Context, identifier, tenantID string) (originClusterID, clipHash string, err error) {
	if tenantID == "" {
		return "", "", status.Error(codes.PermissionDenied, "tenant_id required")
	}
	if identifier == "" {
		return "", "", status.Error(codes.InvalidArgument, "clip id is required")
	}
	row, queryErr := commodoredb.New(s.db).ResolveClipTenantArtifact(ctx, commodoredb.ResolveClipTenantArtifactParams{
		TenantID: tenantID, Identifier: identifier,
	})
	if queryErr != nil {
		if errors.Is(queryErr, sql.ErrNoRows) {
			return "", "", status.Error(codes.NotFound, "clip not found")
		}
		return "", "", status.Errorf(codes.Internal, "tenant lookup failed: %v", queryErr)
	}
	originClusterID, clipHash = row.OriginClusterID, row.ClipHash
	if originClusterID == "" {
		return "", "", status.Error(codes.FailedPrecondition, "clip origin cluster is missing")
	}
	return originClusterID, clipHash, nil
}

func (s *CommodoreServer) assertVodTenant(ctx context.Context, identifier, tenantID string) (originClusterID, vodHash string, err error) {
	if tenantID == "" {
		return "", "", status.Error(codes.PermissionDenied, "tenant_id required")
	}
	if identifier == "" {
		return "", "", status.Error(codes.InvalidArgument, "vod asset id is required")
	}
	row, queryErr := commodoredb.New(s.db).ResolveVODTenantArtifact(ctx, commodoredb.ResolveVODTenantArtifactParams{
		TenantID: tenantID, Identifier: identifier,
	})
	if queryErr != nil {
		if errors.Is(queryErr, sql.ErrNoRows) {
			return "", "", status.Error(codes.NotFound, "vod asset not found")
		}
		return "", "", status.Errorf(codes.Internal, "tenant lookup failed: %v", queryErr)
	}
	originClusterID, vodHash = row.OriginClusterID, row.VodHash
	// A DVR chapter is stored as a vod_asset (origin_type='dvr_chapter') but its retention is
	// governed by the parent DVR's policy/ledger, not per-asset VOD retention. Editing it here
	// would desync the chapter from its recording, so reject — chapter retention is chapter-aware.
	if row.OriginType == "dvr_chapter" {
		return "", "", status.Error(codes.FailedPrecondition, "asset is a DVR chapter; retention is managed by the parent recording")
	}
	if originClusterID == "" {
		return "", "", status.Error(codes.FailedPrecondition, "vod asset origin cluster is missing")
	}
	return originClusterID, vodHash, nil
}

func (t *assetRetentionTarget) readRetentionUntil(ctx context.Context, db *sql.DB, tenantID string) (sql.NullTime, error) {
	queries := commodoredb.New(db)
	params := commodoredb.GetDVRRetentionUntilParams{ArtifactHash: t.hash, TenantID: tenantID}
	switch t.artifactType {
	case "dvr":
		return queries.GetDVRRetentionUntil(ctx, params)
	case "clip":
		return queries.GetClipRetentionUntil(ctx, commodoredb.GetClipRetentionUntilParams(params))
	case "vod":
		return queries.GetVODRetentionUntil(ctx, commodoredb.GetVODRetentionUntilParams(params))
	default:
		return sql.NullTime{}, status.Error(codes.InvalidArgument, "unsupported retention artifact type")
	}
}

func (t *assetRetentionTarget) applyRetentionState(ctx context.Context, db commodoredb.DBTX, tenantID, source string, choiceDays, overrideDays sql.NullInt32, overrideUntil, retentionUntil sql.NullTime) error {
	queries := commodoredb.New(db)
	params := commodoredb.ApplyDVRRetentionStateParams{
		ChoiceDays:      choiceDays,
		OverrideDays:    overrideDays,
		OverrideUntil:   overrideUntil,
		RetentionSource: sql.NullString{String: source, Valid: true},
		RetentionUntil:  retentionUntil,
		ArtifactHash:    t.hash,
		TenantID:        tenantID,
	}
	switch t.artifactType {
	case "dvr":
		return queries.ApplyDVRRetentionState(ctx, params)
	case "clip":
		return queries.ApplyClipRetentionState(ctx, commodoredb.ApplyClipRetentionStateParams(params))
	case "vod":
		return queries.ApplyVODRetentionState(ctx, commodoredb.ApplyVODRetentionStateParams(params))
	default:
		return status.Error(codes.InvalidArgument, "unsupported retention artifact type")
	}
}

// UpdateAssetRetention writes a per-asset retention override and pushes
// the new horizon to Foghorn. retention_days = 0 (set explicitly via the
// optional field) means "keep forever" — Commodore writes NULL retention_until
// and Foghorn's RetentionJob skips the artifact.
func (s *CommodoreServer) UpdateAssetRetention(ctx context.Context, req *commodorepb.UpdateAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if t := req.GetTenantId(); t != "" && t != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if authErr := requireTenantStreamPermission(ctx, "streams:write"); authErr != nil {
		return nil, authErr
	}

	target, err := s.resolveAssetTarget(ctx, req.GetTargetType(), req.GetTargetId(), tenantID)
	if err != nil {
		return nil, err
	}

	bound, bErr := s.fetchEntitlementBound(ctx, tenantID)
	if bErr != nil {
		return nil, status.Errorf(codes.Internal, "entitlement lookup failed: %v", bErr)
	}

	var (
		retentionUntil  time.Time
		retentionDays   int32
		keepForever     bool
		hasUntil        = req.RetentionUntil != nil
		hasDaysExplicit = req.RetentionDays != nil
	)
	if hasUntil && hasDaysExplicit {
		return nil, status.Error(codes.InvalidArgument, "retention_days and retention_until are mutually exclusive")
	}
	switch {
	case hasUntil:
		retentionUntil = req.GetRetentionUntil().AsTime()
		if retentionUntil.Before(time.Now()) {
			return nil, status.Error(codes.InvalidArgument, "retention_until must be in the future")
		}
		retentionDays = daysUntil(retentionUntil)
	case hasDaysExplicit:
		retentionDays = req.GetRetentionDays()
		if retentionDays < 0 {
			return nil, status.Error(codes.InvalidArgument, "retention_days must be >= 0 (0 = keep forever)")
		}
		if retentionDays == 0 {
			keepForever = true
		} else {
			retentionUntil = time.Now().Add(time.Duration(retentionDays) * 24 * time.Hour)
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "either retention_days or retention_until must be set")
	}

	// Free tier cap clamps both finite and "keep forever" overrides.
	if bound > 0 {
		if keepForever || retentionDays > bound {
			retentionDays = bound
			retentionUntil = time.Now().Add(time.Duration(bound) * 24 * time.Hour)
			keepForever = false
		}
	}

	previousUntil, prevErr := target.readRetentionUntil(ctx, s.db, tenantID)
	if prevErr != nil {
		return nil, status.Errorf(codes.Internal, "retention state lookup failed: %v", prevErr)
	}
	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, target.originClusterID)
	if err != nil {
		return nil, err
	}

	overrideReq := &foghornpb.OverrideArtifactRetentionRequest{
		TenantId:         tenantID,
		DvrHash:          target.hash,
		ArtifactType:     target.artifactType,
		MaxRetentionDays: bound,
	}
	if keepForever {
		// retention_days = 0 anchored to ended_at signals Foghorn to clear
		// retention_until (keep forever, RetentionJob skips the artifact).
		overrideReq.RetentionDays = 0
		overrideReq.AnchorToEndedAt = true
	} else {
		overrideReq.RetentionUntil = timestamppb.New(retentionUntil)
	}
	resp, _, err := foghornClient.OverrideArtifactRetention(ctx, overrideReq)
	if err != nil {
		logFoghornCallFailure(s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"artifact_hash": target.hash,
			"artifact_type": target.artifactType,
		}), err, "Foghorn.OverrideArtifactRetention failed")
		return nil, foghornRetentionError(err, "foghorn override")
	}
	if !keepForever && resp.GetRetentionUntil() != nil {
		retentionUntil = resp.GetRetentionUntil().AsTime()
		retentionDays = daysUntil(retentionUntil)
	}

	retentionState := sql.NullTime{Time: retentionUntil, Valid: !keepForever}
	execErr := s.withEventTx(ctx, func(tx *sql.Tx) error {
		if applyErr := target.applyRetentionState(ctx, tx, tenantID, retentionSourceAsset, sql.NullInt32{},
			sql.NullInt32{Int32: retentionDays, Valid: !keepForever}, retentionState, retentionState); applyErr != nil {
			return applyErr
		}
		return s.enqueueEventTx(ctx, tx, s.buildRetentionArtifactEvent(eventRetentionOverrideApplied, tenantID, userID, target, retentionUntil, keepForever), nil)
	})
	if execErr != nil {
		s.restoreFoghornRetention(ctx, foghornClient, tenantID, target, previousUntil)
		return nil, status.Errorf(codes.Internal, "override write failed: %v", execErr)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":      tenantID,
		"artifact_hash":  target.hash,
		"artifact_type":  target.artifactType,
		"retention_days": retentionDays,
		"keep_forever":   keepForever,
	}).Info("Per-asset retention override applied")

	out := &commodorepb.UpdateAssetRetentionResponse{
		TargetId:      target.hash,
		RetentionDays: retentionDays,
		Source:        retentionSourceAsset,
	}
	if !keepForever {
		out.RetentionUntil = timestamppb.New(retentionUntil)
	}
	return out, nil
}

// ResetAssetRetention clears any per-asset override and recomputes the
// horizon from the per-class cascade for the artifact's source stream.
// VOD uses the tenant per-class default (no stream context).
func (s *CommodoreServer) ResetAssetRetention(ctx context.Context, req *commodorepb.ResetAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if t := req.GetTenantId(); t != "" && t != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if authErr := requireTenantStreamPermission(ctx, "streams:write"); authErr != nil {
		return nil, authErr
	}

	target, err := s.resolveAssetTarget(ctx, req.GetTargetType(), req.GetTargetId(), tenantID)
	if err != nil {
		return nil, err
	}

	streamID, sidErr := s.streamIDForAsset(ctx, target, tenantID)
	if sidErr != nil {
		return nil, status.Errorf(codes.Internal, "asset stream lookup failed: %v", sidErr)
	}

	// Determine which cascade layer wins so the retention_source column on
	// the asset row records where the new horizon came from. The cascade
	// itself is computed by resolveInitialRetention below; this mirror is
	// just bookkeeping. Order matches the cascade: per-stream override
	// > per-class tenant default > tier entitlement (clamp).
	source := retentionSourceTier
	if _, ok, streamErr := s.readStreamRetentionOverride(ctx, tenantID, streamID, target.mediaTarget); streamErr == nil && ok {
		source = retentionSourceStream
	} else if _, ok, classErr := s.readTenantPerClassDefault(ctx, tenantID, target.mediaTarget); classErr == nil && ok {
		source = retentionSourceTenant
	}

	resolvedDays, resolveErr := s.resolveInitialRetention(ctx, target.mediaTarget, tenantID, streamID)
	if resolveErr != nil {
		return nil, status.Errorf(codes.Internal, "retention resolve failed: %v", resolveErr)
	}

	bound, bErr := s.fetchEntitlementBound(ctx, tenantID)
	if bErr != nil {
		return nil, status.Errorf(codes.Internal, "entitlement lookup failed: %v", bErr)
	}

	previousUntil, prevErr := target.readRetentionUntil(ctx, s.db, tenantID)
	if prevErr != nil {
		return nil, status.Errorf(codes.Internal, "retention state lookup failed: %v", prevErr)
	}
	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, target.originClusterID)
	if err != nil {
		return nil, err
	}

	// Anchor reset to ended_at for ALL asset types so a 60-day-old clip
	// reset to a 30-day default doesn't grant another 30 days from now.
	overrideReq := &foghornpb.OverrideArtifactRetentionRequest{
		TenantId:         tenantID,
		DvrHash:          target.hash,
		ArtifactType:     target.artifactType,
		RetentionDays:    resolvedDays,
		AnchorToEndedAt:  true,
		MaxRetentionDays: bound,
	}
	resp, _, err := foghornClient.OverrideArtifactRetention(ctx, overrideReq)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"artifact_hash": target.hash,
			"artifact_type": target.artifactType,
		}).Error("Foghorn.OverrideArtifactRetention failed during reset")
		return nil, foghornRetentionError(err, "foghorn reset")
	}

	keepForever := resolvedDays == 0
	var newUntil time.Time
	if !keepForever {
		if resp.GetRetentionUntil() == nil {
			s.restoreFoghornRetention(ctx, foghornClient, tenantID, target, previousUntil)
			return nil, status.Error(codes.Internal, "foghorn reset returned no retention_until")
		}
		newUntil = resp.GetRetentionUntil().AsTime()
	}
	retentionDays := resolvedDays
	if !keepForever {
		retentionDays = daysUntil(newUntil)
	}

	execErr := s.withEventTx(ctx, func(tx *sql.Tx) error {
		if applyErr := target.applyRetentionState(ctx, tx, tenantID, source, nullableDays(&resolvedDays), sql.NullInt32{}, sql.NullTime{},
			sql.NullTime{Time: newUntil, Valid: !keepForever}); applyErr != nil {
			return applyErr
		}
		return s.enqueueEventTx(ctx, tx, s.buildRetentionArtifactEvent(eventRetentionOverrideReset, tenantID, userID, target, newUntil, keepForever), nil)
	})
	if execErr != nil {
		s.restoreFoghornRetention(ctx, foghornClient, tenantID, target, previousUntil)
		return nil, status.Errorf(codes.Internal, "override clear failed: %v", execErr)
	}

	out := &commodorepb.UpdateAssetRetentionResponse{
		TargetId:      target.hash,
		RetentionDays: retentionDays,
		Source:        source,
	}
	if !keepForever {
		out.RetentionUntil = timestamppb.New(newUntil)
	}
	return out, nil
}

func (s *CommodoreServer) buildRetentionPolicyEvent(tenantID, userID, column string) *ipcpb.ServiceEvent {
	return &ipcpb.ServiceEvent{
		EventType:    eventRetentionPolicyChanged,
		Timestamp:    timestamppb.Now(),
		Source:       commodoreEventSource,
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "tenant",
		ResourceId:   tenantID,
		Payload: &ipcpb.ServiceEvent_TenantEvent{TenantEvent: &ipcpb.TenantEvent{
			TenantId:      tenantID,
			ChangedFields: []string{column},
		}},
	}
}

func (s *CommodoreServer) buildRetentionArtifactEvent(eventType, tenantID, userID string, target *assetRetentionTarget, retentionUntil time.Time, keepForever bool) *ipcpb.ServiceEvent {
	event := &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       commodoreEventSource,
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "artifact",
		ResourceId:   target.hash,
		Payload: &ipcpb.ServiceEvent_ArtifactEvent{ArtifactEvent: &ipcpb.ArtifactEvent{
			ArtifactType: retentionArtifactType(target.artifactType),
			ArtifactId:   target.hash,
			Status:       eventType,
		}},
	}
	if !keepForever {
		expiresAt := retentionUntil.Unix()
		event.GetArtifactEvent().ExpiresAt = &expiresAt
	}
	return event
}

func retentionArtifactType(t string) ipcpb.ArtifactEvent_ArtifactType {
	switch t {
	case "clip":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP
	case "dvr":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR
	case "vod":
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD
	default:
		return ipcpb.ArtifactEvent_ARTIFACT_TYPE_UNSPECIFIED
	}
}
