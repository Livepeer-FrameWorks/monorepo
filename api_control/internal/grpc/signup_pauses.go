package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	signupMethodWallet = "wallet"
	signupMethodEmail  = "email"

	// signupPauseMaxLifetime bounds how long a forgotten pause refuses every
	// new account.
	signupPauseMaxLifetime = 24 * time.Hour

	signupPauseAuditType = "signup_pause"
)

// refuseNewAccount decides whether an account may be created with the method
// from the client address. Both account creation paths call it, after an
// existing wallet has signed in and before anything is written.
func (s *CommodoreServer) refuseNewAccount(ctx context.Context, method, clientIP string) error {
	paused, err := commodoredb.New(s.db).SignupsPaused(ctx, method)
	if err != nil {
		return status.Error(codes.Unavailable, "sign-up state unavailable")
	}
	if paused {
		s.observeBlocklistRefusal(blocklist.Type(signupPauseAuditType), blocklistPointSignup, "", logging.Fields{"signup_method": method})
		s.countSignupRefusal(ctx, method, signupRefusedPaused)
		return grpcutil.SignupsPausedError()
	}
	err = s.refuseBlockedSignupAddress(ctx, clientIP)
	if grpcutil.IsNetworkRefused(err) {
		s.countSignupRefusal(ctx, method, signupRefusedBlocked)
	}
	return err
}

func signupMethods(raw []string) ([]string, error) {
	methods := make([]string, 0, len(raw))
	for _, method := range raw {
		method = strings.ToLower(strings.TrimSpace(method))
		if method != signupMethodWallet && method != signupMethodEmail {
			return nil, status.Error(codes.InvalidArgument, "methods must be wallet, email or both")
		}
		methods = append(methods, method)
	}
	slices.Sort(methods)
	if methods = slices.Compact(methods); len(methods) == 0 {
		return nil, status.Error(codes.InvalidArgument, "methods is required")
	}
	return methods, nil
}

func auditSignupPauseTx(ctx context.Context, q *commodoredb.Queries, row commodoredb.PauseSignupsRow, action, actor, reason string) error {
	return q.RecordBlocklistAudit(ctx, commodoredb.RecordBlocklistAuditParams{
		EntryID: row.ID, EntryType: signupPauseAuditType, Value: row.Method,
		Action: action, Actor: actor, Reason: reason, ExpiresAt: sql.NullTime{Time: row.ExpiresAt, Valid: true}, Cause: blockedForAbuse,
	})
}

func activeSignupPauses(ctx context.Context, q *commodoredb.Queries) ([]*commodorepb.SignupPause, error) {
	rows, err := q.ListSignupPauses(ctx)
	if err != nil {
		return nil, err
	}
	pauses := make([]*commodorepb.SignupPause, 0, len(rows))
	for _, row := range rows {
		pauses = append(pauses, &commodorepb.SignupPause{
			Method: row.Method, Reason: row.Reason, PausedBy: row.PausedBy,
			PausedAt: timestamppb.New(row.PausedAt), ExpiresAt: timestamppb.New(row.ExpiresAt),
		})
	}
	return pauses, nil
}

// AdminPauseSignups refuses new accounts of the given methods until the pause
// expires. A method that is already paused gets the new reason and expiry.
// Only platform-operator JWTs may call it.
func (s *CommodoreServer) AdminPauseSignups(ctx context.Context, req *commodorepb.AdminPauseSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	methods, err := signupMethods(req.GetMethods())
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	now := time.Now()
	if req.GetExpiresAt() == nil || !req.GetExpiresAt().AsTime().After(now) || req.GetExpiresAt().AsTime().After(now.Add(signupPauseMaxLifetime)) {
		return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future and at most 24 hours ahead")
	}
	actor := middleware.GetUserID(ctx)
	response := &commodorepb.AdminSignupPausesResponse{ChangedMethods: methods}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		for _, method := range methods {
			row, txErr := q.PauseSignups(ctx, commodoredb.PauseSignupsParams{
				Method: method, Reason: reason, PausedBy: actor, ExpiresAt: req.GetExpiresAt().AsTime(),
			})
			if txErr != nil {
				return txErr
			}
			if txErr = auditSignupPauseTx(ctx, q, row, "added", actor, reason); txErr != nil {
				return txErr
			}
		}
		txErr := s.enqueueOperatorActionTx(ctx, tx, "signups", "", &ipcpb.OperatorActionEvent{
			Action: "signups_paused", Subject: strings.Join(methods, ", "), ExpiresAt: req.GetExpiresAt(),
		})
		if txErr != nil {
			return txErr
		}
		response.Pauses, txErr = activeSignupPauses(ctx, q)
		return txErr
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_pause_signups"), err,
			"Failed to pause sign-ups", status.Error(codes.Internal, "failed to pause sign-ups"))
	}
	return response, nil
}

// AdminListSignupPauses lists the unexpired pauses.
func (s *CommodoreServer) AdminListSignupPauses(ctx context.Context, _ *commodorepb.AdminListSignupPausesRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	pauses, err := activeSignupPauses(ctx, commodoredb.New(s.db))
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_signup_pauses"), err,
			"Failed to list sign-up pauses", status.Error(codes.Internal, "failed to list sign-up pauses"))
	}
	return &commodorepb.AdminSignupPausesResponse{Pauses: pauses}, nil
}

// AdminResumeSignups lifts the unexpired pauses of the given methods. A method
// that is not paused is left out of changed_methods.
func (s *CommodoreServer) AdminResumeSignups(ctx context.Context, req *commodorepb.AdminResumeSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	methods, err := signupMethods(req.GetMethods())
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	response := &commodorepb.AdminSignupPausesResponse{}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		response.ChangedMethods = nil
		q := commodoredb.New(tx)
		for _, method := range methods {
			row, txErr := q.ResumeSignups(ctx, method)
			if errors.Is(txErr, sql.ErrNoRows) {
				continue
			}
			if txErr != nil {
				return txErr
			}
			if txErr = auditSignupPauseTx(ctx, q, commodoredb.PauseSignupsRow(row), "removed", middleware.GetUserID(ctx), reason); txErr != nil {
				return txErr
			}
			response.ChangedMethods = append(response.ChangedMethods, method)
		}
		if len(response.ChangedMethods) > 0 {
			if txErr := s.enqueueOperatorActionTx(ctx, tx, "signups", "", &ipcpb.OperatorActionEvent{
				Action: "signups_resumed", Subject: strings.Join(response.ChangedMethods, ", "),
			}); txErr != nil {
				return txErr
			}
		}
		var txErr error
		response.Pauses, txErr = activeSignupPauses(ctx, q)
		return txErr
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_resume_signups"), err,
			"Failed to resume sign-ups", status.Error(codes.Internal, "failed to resume sign-ups"))
	}
	return response, nil
}
