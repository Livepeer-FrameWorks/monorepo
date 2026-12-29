package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type ingestStopPayload struct {
	StreamID         string `json:"stream_id"`
	InternalName     string `json:"internal_name"`
	ClaimID          string `json:"claim_id"`
	ControlCellID    string `json:"control_cell_id"`
	RefreshAuthority bool   `json:"refresh_authority"`
	// Pull names an operator-blocked pull input. It has no publisher claim,
	// so the stop goes by name to every cell that holds the stream.
	Pull bool `json:"pull,omitempty"`
	// Ended names a push stream whose publisher claim was released recently.
	// The stop goes to every cell that holds the stream and reaches only
	// publishers of ended sessions.
	Ended bool `json:"ended,omitempty"`
}

// enqueuePullInputStop queues the stop of a blocked pull stream's input. The
// stop publishes the stream's denied authority first, so the input cannot be
// started again on a cell's previous authority.
func enqueuePullInputStop(ctx context.Context, queries *commodoredb.Queries, stream commodoredb.GetOperatorStreamByIDRow) (bool, error) {
	return enqueueIngestStopPayload(ctx, queries, stream.TenantID, "requested", ingestStopPayload{StreamID: stream.ID, InternalName: stream.InternalName, RefreshAuthority: true, Pull: true})
}

func enqueueIngestStop(ctx context.Context, queries *commodoredb.Queries, tenant string, target commodoredb.LockIngestStopTargetRow, refreshAuthority bool) (bool, error) {
	reason := "requested"
	if refreshAuthority {
		reason = "key_rotated"
	}
	return enqueueIngestStopAs(ctx, queries, tenant, target, refreshAuthority, reason)
}

// enqueueIngestStopAs queues the stop under reason, which must be one the
// owning Foghorn accepts: "requested" or "key_rotated".
func enqueueIngestStopAs(ctx context.Context, queries *commodoredb.Queries, tenant string, target commodoredb.LockIngestStopTargetRow, refreshAuthority bool, reason string) (bool, error) {
	if target.IngestMode != "push" {
		return false, ingestStopModeError(target.IngestMode)
	}
	if !target.ActiveIngestClaimID.Valid || strings.TrimSpace(target.ActiveIngestClaimID.String) == "" {
		if !target.ClaimRecentlyReleased {
			return false, nil
		}
		return enqueueIngestStopPayload(ctx, queries, tenant, reason, ingestStopPayload{StreamID: target.ID, InternalName: target.InternalName, RefreshAuthority: refreshAuthority, Ended: true})
	}
	if target.ControlCellID == "" {
		return false, status.Error(codes.Unavailable, "active ingest owner is unavailable")
	}
	return enqueueIngestStopPayload(ctx, queries, tenant, reason, ingestStopPayload{StreamID: target.ID, InternalName: target.InternalName, ClaimID: target.ActiveIngestClaimID.String, ControlCellID: target.ControlCellID, RefreshAuthority: refreshAuthority})
}

func enqueueIngestStopPayload(ctx context.Context, queries *commodoredb.Queries, tenant, reason string, stop ingestStopPayload) (bool, error) {
	payload, err := json.Marshal(stop)
	if err != nil {
		return false, err
	}
	requestID := uuid.NewString()
	if err := queries.EnqueueIngestStopObligation(ctx, commodoredb.EnqueueIngestStopObligationParams{TargetKey: "ingest_stop:" + requestID, TenantID: tenant, Reason: reason, SourceEventID: requestID, Payload: payload}); err != nil {
		return false, txStatus(status.Error(codes.Internal, "failed to record ingest stop"), err)
	}
	return true, nil
}

func ingestStopModeError(mode string) error {
	if mode == "pull" {
		return status.Error(codes.FailedPrecondition, "to stop a pull stream set pullSource.enabled=false")
	}
	return status.Error(codes.FailedPrecondition, "ingest disconnect is available only for push streams")
}

func (s *CommodoreServer) DisconnectIngest(ctx context.Context, request *pb.DisconnectIngestRequest) (*pb.DisconnectIngestResponse, error) {
	user, tenant, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if err = requireTenantStreamPermission(ctx, "streams:write"); err != nil {
		return nil, err
	}
	if !globalid.IsUUID(request.GetStreamId()) {
		return nil, status.Error(codes.InvalidArgument, "stream_id must be a UUID")
	}
	mode, err := commodoredb.New(s.dbFor(ctx)).GetStreamIngestModeForUser(ctx, commodoredb.GetStreamIngestModeForUserParams{ID: request.GetStreamId(), UserID: user, TenantID: tenant})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "stream catalog unavailable")
	}
	if mode != "push" {
		return nil, ingestStopModeError(mode)
	}
	var response *pb.DisconnectIngestResponse
	err = s.withStatusTx(ctx, func(error) error { return status.Error(codes.Internal, "failed to begin ingest disconnect") }, func(error) error { return status.Error(codes.Internal, "failed to commit ingest disconnect") }, func(tx *sql.Tx) error {
		response = nil
		queries := commodoredb.New(tx)
		target, readErr := queries.LockIngestStopTarget(ctx, commodoredb.LockIngestStopTargetParams{TenantID: tenant, UserID: user, StreamID: request.GetStreamId()})
		if errors.Is(readErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "stream not found")
		}
		if readErr != nil {
			return txStatus(status.Error(codes.Internal, "failed to lock ingest owner"), readErr)
		}
		requested, enqueueErr := enqueueIngestStop(ctx, queries, tenant, target, false)
		if enqueueErr != nil {
			return enqueueErr
		}
		response = &pb.DisconnectIngestResponse{StreamId: target.ID, StopRequested: requested}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

func (s *CommodoreServer) processIngestStopObligations(ctx context.Context) {
	s.processMediaAuthorityObligationLane(ctx, commodoredb.MediaAuthorityLaneIngestStop, mediaAuthorityObligationLease, mediaAuthorityRefreshTimeout)
}

func (s *CommodoreServer) purgeCompletedIngestStops(ctx context.Context) {
	if _, err := commodoredb.New(s.dbFor(ctx)).PurgeCompletedIngestStops(ctx); err != nil {
		s.logger.WithError(err).Warn("Failed to purge completed ingest stops")
	}
}

func (s *CommodoreServer) applyIngestStopObligation(ctx context.Context, row commodoredb.ClaimMediaAuthorityObligationsRow) error {
	raw, err := commodoredb.New(s.dbFor(ctx)).GetIngestStopObligationPayload(ctx, commodoredb.GetIngestStopObligationPayloadParams{TenantID: row.TenantID, TargetKey: row.TargetKey})
	if err != nil {
		return err
	}
	var payload ingestStopPayload
	if err = json.Unmarshal(raw, &payload); err != nil {
		return parkAuthorityCompile("invalid_ingest_stop_payload", err)
	}
	if _, err = uuid.Parse(payload.StreamID); err != nil {
		return parkAuthorityCompile("invalid_ingest_stop_stream", err)
	}
	if payload.Pull {
		return s.applyPullInputStop(ctx, row, payload)
	}
	if payload.InternalName == "" || !payload.Ended && (payload.ControlCellID == "" || strings.TrimSpace(payload.ClaimID) == "" || len(payload.ClaimID) > 64) {
		return parkAuthorityCompile("incomplete_ingest_stop_payload", errors.New("ingest stop has no exact publisher binding"))
	}
	if row.LastReason != "requested" && row.LastReason != "key_rotated" {
		return parkAuthorityCompile("invalid_ingest_stop_reason", errors.New("unknown ingest stop reason"))
	}
	if payload.RefreshAuthority {
		if !s.mediaAuthorityEnabled() {
			return errors.New("media authority compiler is not configured")
		}
		target := commodoredb.LiveStreamMediaAuthorityTarget(payload.StreamID)
		// Publish the rotated credentials before allowing the old generation's stop to complete.
		if err = s.withMediaAuthorityCompileFence(ctx, target.Key, func(compileCtx context.Context) error {
			return s.compileLiveStreamAuthority(compileCtx, payload.StreamID)
		}); err != nil {
			return err
		}
	}
	if payload.Ended {
		return s.stopOnCells(ctx, row.TenantID, payload.StreamID, nil, func(callCtx context.Context, client *foghornclient.GRPCClient) error {
			return client.StopEndedTenantPublishers(callCtx, row.TenantID, payload.StreamID, row.LastReason, payload.InternalName)
		})
	}
	client, resolveErr := s.resolveFoghornForClusterDirect(ctx, payload.ControlCellID)
	if resolveErr != nil {
		return s.settleRetiredIngestCells(ctx, row.TenantID, []string{payload.ControlCellID}, []error{resolveErr}, []bool{true})
	}
	_, _, stopErr := client.TerminateClaimedTenantStream(ctx, row.TenantID, payload.StreamID, row.LastReason, payload.InternalName, payload.ClaimID)
	if stopErr != nil {
		return s.settleRetiredIngestCells(ctx, row.TenantID, []string{payload.ControlCellID}, []error{stopErr}, []bool{ingestCellUnreachable(stopErr)})
	}
	return nil
}

// applyPullInputStop ends a blocked pull stream's input on every cell that
// holds the stream, after its denied authority is published. A block lifted
// before the stop ran leaves the input running.
func (s *CommodoreServer) applyPullInputStop(ctx context.Context, row commodoredb.ClaimMediaAuthorityObligationsRow, payload ingestStopPayload) error {
	if payload.InternalName == "" {
		return parkAuthorityCompile("incomplete_ingest_stop_payload", errors.New("pull input stop has no stream name"))
	}
	stream, err := commodoredb.New(s.dbFor(ctx)).GetOperatorStreamByID(ctx, payload.StreamID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stream.TenantID != row.TenantID || !stream.BlockedAt.Valid {
		return nil
	}
	if payload.RefreshAuthority {
		if !s.mediaAuthorityEnabled() {
			return errors.New("media authority compiler is not configured")
		}
		target := commodoredb.LiveStreamMediaAuthorityTarget(payload.StreamID)
		if err = s.withMediaAuthorityCompileFence(ctx, target.Key, func(compileCtx context.Context) error {
			return s.compileLiveStreamAuthority(compileCtx, payload.StreamID)
		}); err != nil {
			return err
		}
	}
	return s.stopStreamOnCells(ctx, row.TenantID, payload.StreamID, []string{payload.InternalName}, operatorBlockedRevision, nil)
}

func (s *CommodoreServer) RefreshStreamKeyAndEndIngest(ctx context.Context, request *pb.RefreshStreamKeyRequest) (*pb.RefreshStreamKeyResponse, error) {
	copy := proto.CloneOf(request)
	if copy == nil {
		return nil, status.Error(codes.InvalidArgument, "stream_id is required")
	}
	copy.EndActiveSession = true
	return s.RefreshStreamKey(ctx, copy)
}
