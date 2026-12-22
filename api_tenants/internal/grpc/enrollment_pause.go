package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	enrollmentPauseMaxReason = 1024

	auditEnrollmentPaused  = "paused"
	auditEnrollmentResumed = "resumed"
)

var errEnrollmentPaused = errors.New("new clusters and first-time machines are paused")

// refuseDuringEnrollmentPause refuses a new cluster or first-time machine
// while the operator's pause is in force. clusterID is the existing cluster a
// machine joins, or empty; tenantIDs are the accounts acting. Callers check a
// suspension first, so a suspended Enterprise account is refused as suspended.
// Existing clusters and enrolled machines never reach it.
func (s *QuartermasterServer) refuseDuringEnrollmentPause(ctx context.Context, queries *quartermasterdb.Queries, clusterID string, tenantIDs ...string) error {
	paused, err := s.enrollmentPaused(ctx, queries, clusterID, tenantIDs...)
	if err != nil || !paused {
		return err
	}
	return s.enrollmentPauseRefusal(clusterID, tenantIDs)
}

func (s *QuartermasterServer) enrollmentPaused(ctx context.Context, queries *quartermasterdb.Queries, clusterID string, tenantIDs ...string) (bool, error) {
	if tenantIDs == nil {
		tenantIDs = []string{}
	}
	paused, err := queries.EnrollmentPausedFor(ctx, quartermasterdb.EnrollmentPausedForParams{TenantIds: tenantIDs, ClusterID: clusterID})
	if err != nil {
		return false, txStatusErrorf(err, codes.Internal, "check enrollment pause: %v", err)
	}
	return paused, nil
}

func (s *QuartermasterServer) enrollmentPauseRefusal(clusterID string, tenantIDs []string) error {
	s.logger.WithFields(logging.Fields{"cluster_id": clusterID, "tenant_ids": tenantIDs}).
		Warn("Refused a new cluster or machine during the enrollment pause")
	return txStatusErrorf(errEnrollmentPaused, codes.FailedPrecondition,
		"new clusters and first-time machines are temporarily paused; existing ones keep working")
}

func enrollmentPauseProto(row quartermasterdb.GetEnrollmentPauseRow) *quartermasterpb.EnrollmentPause {
	pause := &quartermasterpb.EnrollmentPause{Reason: row.Reason, PausedBy: row.PausedBy, PausedAt: timestamppb.New(row.PausedAt)}
	if row.ExpiresAt.Valid {
		pause.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	return pause
}

func enrollmentPauseReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" || len(reason) > enrollmentPauseMaxReason {
		return "", status.Errorf(codes.InvalidArgument, "reason is required and holds at most %d bytes", enrollmentPauseMaxReason)
	}
	return reason, nil
}

func (s *QuartermasterServer) enqueueEnrollmentActionTx(ctx context.Context, tx *sql.Tx, action *ipcpb.OperatorActionEvent) error {
	_, err := s.EnqueueServiceEventTx(ctx, tx, &ipcpb.ServiceEvent{
		EventType: serviceevents.OperatorAction, Source: "quartermaster", Timestamp: timestamppb.Now(),
		UserId: middleware.GetUserID(ctx), ResourceType: "enrollment",
		Payload: &ipcpb.ServiceEvent_OperatorActionEvent{OperatorActionEvent: action},
	})
	return err
}

// AdminPauseEnrollment starts the pause or replaces its reason and expiry.
// Only platform-operator JWTs may call it.
func (s *QuartermasterServer) AdminPauseEnrollment(ctx context.Context, req *quartermasterpb.AdminPauseEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	reason, err := enrollmentPauseReason(req.GetReason())
	if err != nil {
		return nil, err
	}
	expiresAt := sql.NullTime{}
	if req.GetExpiresAt() != nil {
		expiresAt = sql.NullTime{Time: req.GetExpiresAt().AsTime(), Valid: true}
		if !expiresAt.Time.After(time.Now()) {
			return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future")
		}
	}
	actor := middleware.GetUserID(ctx)
	var response *quartermasterpb.AdminEnrollmentPauseResponse
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := quartermasterdb.New(tx)
		row, txErr := q.PauseEnrollment(ctx, quartermasterdb.PauseEnrollmentParams{Reason: reason, PausedBy: actor, ExpiresAt: expiresAt})
		if txErr != nil {
			return txErr
		}
		response = &quartermasterpb.AdminEnrollmentPauseResponse{Pause: enrollmentPauseProto(quartermasterdb.GetEnrollmentPauseRow(row)), Changed: true}
		if txErr = q.RecordEnrollmentPauseAudit(ctx, quartermasterdb.RecordEnrollmentPauseAuditParams{
			Action: auditEnrollmentPaused, ActorUserID: actor, Reason: reason, ExpiresAt: expiresAt,
		}); txErr != nil {
			return txErr
		}
		return s.enqueueEnrollmentActionTx(ctx, tx, &ipcpb.OperatorActionEvent{Action: "enrollment_paused", ExpiresAt: response.GetPause().GetExpiresAt()})
	})
	if err != nil {
		return nil, retryableTxStatus(err, "pause enrollment")
	}
	return response, nil
}

// AdminGetEnrollmentPause reads the pause in force. Only platform-operator
// JWTs may call it.
func (s *QuartermasterServer) AdminGetEnrollmentPause(ctx context.Context, _ *quartermasterpb.AdminGetEnrollmentPauseRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	row, err := quartermasterdb.New(s.db).GetEnrollmentPause(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return &quartermasterpb.AdminEnrollmentPauseResponse{}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read enrollment pause: %v", err)
	}
	return &quartermasterpb.AdminEnrollmentPauseResponse{Pause: enrollmentPauseProto(row)}, nil
}

// AdminResumeEnrollment lifts the pause. Lifting one that is not in force
// changes nothing. Only platform-operator JWTs may call it.
func (s *QuartermasterServer) AdminResumeEnrollment(ctx context.Context, req *quartermasterpb.AdminResumeEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	reason, err := enrollmentPauseReason(req.GetReason())
	if err != nil {
		return nil, err
	}
	response := &quartermasterpb.AdminEnrollmentPauseResponse{}
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := quartermasterdb.New(tx)
		changed, txErr := q.ResumeEnrollment(ctx)
		if txErr != nil && !errors.Is(txErr, sql.ErrNoRows) {
			return txErr
		}
		response.Changed = changed
		if !changed {
			return nil
		}
		if txErr = q.RecordEnrollmentPauseAudit(ctx, quartermasterdb.RecordEnrollmentPauseAuditParams{
			Action: auditEnrollmentResumed, ActorUserID: middleware.GetUserID(ctx), Reason: reason,
		}); txErr != nil {
			return txErr
		}
		return s.enqueueEnrollmentActionTx(ctx, tx, &ipcpb.OperatorActionEvent{Action: "enrollment_resumed"})
	})
	if err != nil {
		return nil, retryableTxStatus(err, "resume enrollment")
	}
	return response, nil
}
