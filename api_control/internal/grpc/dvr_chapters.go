package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Commodore — DVR chapter pass-through (gateway → Commodore → Foghorn)
// Commodore is the customer-facing intermediary. It validates tenant
// ownership of the DVR artifact, then forwards the request to Foghorn,
// which owns the dvr_segments ledger and chapter materialization.
//
// UTC-only — civil-time chapters resolve at the edge and submit
// (start_ms, end_ms) directly. No timezone state in Commodore.

// RetrieveDVRChapter validates tenant ownership then forwards to the
// DVR's origin Foghorn (where the dvr_segments ledger and chapter rows live).
func (s *CommodoreServer) RetrieveDVRChapter(ctx context.Context, req *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}
	if intervalErr := validateChapterRequestInterval(req.GetMode(), req.GetIntervalSeconds()); intervalErr != nil {
		return nil, intervalErr
	}
	originClusterID, dvrHash, err := s.assertDVRTenant(ctx, req.GetDvrArtifactId(), tenantID)
	if err != nil {
		return nil, err
	}
	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, originClusterID)
	if err != nil {
		return nil, err
	}
	req.TenantId = tenantID
	req.DvrArtifactId = dvrHash
	resp, trailers, err := foghornClient.RetrieveDVRChapter(ctx, req)
	if err != nil {
		entry := s.logger.WithFields(logrus.Fields{
			"operation":        "retrieve_chapter",
			"tenant_id":        tenantID,
			"dvr_hash":         dvrHash,
			"mode":             req.GetMode(),
			"interval_seconds": req.GetIntervalSeconds(),
			"start_ms":         req.GetStartMs(),
			"end_ms":           req.GetEndMs(),
		})
		// A range with no chapter is the normal answer to a client that names
		// a range the recording has not produced; API clients ask it at a high
		// rate, so the miss logs at debug and reaches the caller as NotFound.
		if status.Code(err) == codes.NotFound {
			entry.WithError(err).WithField("grpc_code", codes.NotFound.String()).Debug("Foghorn.RetrieveDVRChapter failed")
		} else {
			logFoghornCallFailure(entry, err, "Foghorn.RetrieveDVRChapter failed")
		}
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	return resp, nil
}

// ListDVRChapters validates tenant ownership then forwards to the DVR's
// origin Foghorn.
func (s *CommodoreServer) ListDVRChapters(ctx context.Context, req *foghorncontrolpb.ListDVRChaptersRequest) (*foghorncontrolpb.ListDVRChaptersResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}
	if intervalErr := validateChapterRequestInterval(req.GetMode(), req.GetIntervalSeconds()); intervalErr != nil {
		return nil, intervalErr
	}
	originClusterID, dvrHash, err := s.assertDVRTenant(ctx, req.GetDvrArtifactId(), tenantID)
	if err != nil {
		return nil, err
	}
	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, originClusterID)
	if err != nil {
		return nil, err
	}
	req.TenantId = tenantID
	req.DvrArtifactId = dvrHash
	resp, trailers, err := foghornClient.ListDVRChapters(ctx, req)
	if err != nil {
		logFoghornCallFailure(s.logger.WithFields(logrus.Fields{
			"operation":        "list_chapters",
			"tenant_id":        tenantID,
			"dvr_hash":         dvrHash,
			"mode":             req.GetMode(),
			"interval_seconds": req.GetIntervalSeconds(),
			"range_start_ms":   req.GetRangeStartMs(),
			"range_end_ms":     req.GetRangeEndMs(),
		}), err, "Foghorn.ListDVRChapters failed")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	return resp, nil
}

// validateChapterRequestInterval refuses a fixed_interval chapter request
// whose interval lies outside the bounds Foghorn accepts, before the tenant
// lookup and the Foghorn call. Foghorn applies the same dvrpolicy bounds and
// stays the authority for every other request field.
func validateChapterRequestInterval(mode string, intervalSeconds int32) error {
	if mode != dvrChapterModeFixedInterval || dvrpolicy.ValidChapterInterval(intervalSeconds) {
		return nil
	}
	return status.Errorf(codes.InvalidArgument, "interval_seconds must be between %d and %d for fixed_interval mode",
		dvrpolicy.MinChapterIntervalSeconds, dvrpolicy.MaxChapterIntervalSeconds)
}

// assertDVRTenant verifies the DVR artifact belongs to the given tenant and
// returns the (origin_cluster_id, dvr_hash) pair. The caller's identifier
// may be the dvr_recordings UUID (DVRRequest.id), the dvr_hash
// (DVRRequest.dvrHash), or the public playback_id (DVRRequest.playbackId);
// all three resolve to the same row. The returned dvr_hash is what Foghorn
// keys ledger and chapter rows on, so the caller forwards THAT (not the
// user-supplied id) downstream.
func (s *CommodoreServer) assertDVRTenant(ctx context.Context, dvrIdentifier, tenantID string) (originClusterID, dvrHash string, err error) {
	if tenantID == "" {
		return "", "", status.Error(codes.PermissionDenied, "tenant_id required")
	}
	if dvrIdentifier == "" {
		return "", "", status.Error(codes.InvalidArgument, "dvr id is required")
	}
	// dvr_hash is 32 hex chars; UUIDs are 36 chars with dashes; playback_id
	// is the rotatable public key minted at recording start. The OR handles
	// all three without forcing the caller to pre-disambiguate so the
	// webapp's viewer-endpoint URL (which carries the public playback_id)
	// works for chapter listing too.
	row, queryErr := commodoredb.New(s.db).ResolveDVRTenantArtifact(ctx, commodoredb.ResolveDVRTenantArtifactParams{
		TenantID: tenantID, Identifier: dvrIdentifier,
	})
	if queryErr != nil {
		if errors.Is(queryErr, sql.ErrNoRows) {
			return "", "", status.Error(codes.NotFound, "DVR not found")
		}
		return "", "", status.Errorf(codes.Internal, "tenant lookup failed: %v", queryErr)
	}
	originClusterID, dvrHash = row.OriginClusterID, row.DvrHash
	if originClusterID == "" {
		return "", "", status.Error(codes.FailedPrecondition, "DVR origin cluster is missing")
	}
	return originClusterID, dvrHash, nil
}
