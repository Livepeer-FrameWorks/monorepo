package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// operatorReadTokenPrefix differs from the API token prefix, so neither
	// kind can be taken for the other.
	operatorReadTokenPrefix      = "fwr_"
	operatorReadTokenShown       = len(operatorReadTokenPrefix) + 8
	operatorReadTokenMaxLifetime = 90 * 24 * time.Hour
	operatorReadTokenMaxName     = 100
	operatorReadTokenListLimit   = 200

	operatorReadScopeActivity = "activity:read"
)

// AdminCreateOperatorReadToken creates a credential that can read the account
// activity feed and nothing else. Its value is returned only here. Only
// platform-operator JWTs may call it.
func (s *CommodoreServer) AdminCreateOperatorReadToken(ctx context.Context, req *commodorepb.AdminCreateOperatorReadTokenRequest) (*commodorepb.AdminCreateOperatorReadTokenResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" || len(name) > operatorReadTokenMaxName {
		return nil, status.Errorf(codes.InvalidArgument, "name is required and holds at most %d bytes", operatorReadTokenMaxName)
	}
	now := time.Now()
	if req.GetExpiresAt() == nil || !req.GetExpiresAt().AsTime().After(now) || req.GetExpiresAt().AsTime().After(now.Add(operatorReadTokenMaxLifetime)) {
		return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future and at most 90 days ahead")
	}
	secret, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to create the read token")
	}
	value, actor := operatorReadTokenPrefix+secret, middleware.GetUserID(ctx)
	response := &commodorepb.AdminCreateOperatorReadTokenResponse{Value: value, Token: &commodorepb.OperatorReadToken{
		Prefix: value[:operatorReadTokenShown], Name: name, Scope: operatorReadScopeActivity, CreatedBy: actor, ExpiresAt: req.GetExpiresAt(),
	}}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		row, txErr := commodoredb.New(tx).CreateOperatorReadToken(ctx, commodoredb.CreateOperatorReadTokenParams{
			TokenHash: hashToken(value), TokenPrefix: response.GetToken().GetPrefix(), Name: name, Scope: operatorReadScopeActivity,
			CreatedBy: actor, ExpiresAt: req.GetExpiresAt().AsTime(),
		})
		if txErr != nil {
			return txErr
		}
		response.Token.Id, response.Token.CreatedAt = row.ID, timestamppb.New(row.CreatedAt)
		return s.enqueueOperatorActionTx(ctx, tx, "operator_read_token", row.ID, &ipcpb.OperatorActionEvent{
			Action: "read_token_created", Subject: operatorReadScopeActivity, ExpiresAt: req.GetExpiresAt(),
		})
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_create_operator_read_token"), err,
			"Failed to create operator read token", status.Error(codes.Internal, "failed to create the read token"))
	}
	return response, nil
}

// AdminListOperatorReadTokens lists the newest tokens, revoked and expired
// ones included, without their values.
func (s *CommodoreServer) AdminListOperatorReadTokens(ctx context.Context, _ *commodorepb.AdminListOperatorReadTokensRequest) (*commodorepb.AdminListOperatorReadTokensResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	rows, err := commodoredb.New(s.db).ListOperatorReadTokens(ctx, operatorReadTokenListLimit)
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_operator_read_tokens"), err,
			"Failed to list operator read tokens", status.Error(codes.Internal, "failed to list the read tokens"))
	}
	response := &commodorepb.AdminListOperatorReadTokensResponse{}
	for _, row := range rows {
		response.Tokens = append(response.Tokens, &commodorepb.OperatorReadToken{
			Id: row.ID, Prefix: row.TokenPrefix, Name: row.Name, Scope: row.Scope, CreatedBy: row.CreatedBy,
			CreatedAt: timestamppb.New(row.CreatedAt), ExpiresAt: timestamppb.New(row.ExpiresAt),
			RevokedAt: optionalTimestamp(row.RevokedAt), LastUsedAt: optionalTimestamp(row.LastUsedAt),
		})
	}
	return response, nil
}

// AdminRevokeOperatorReadToken ends a token at once. Only platform-operator
// JWTs may call it.
func (s *CommodoreServer) AdminRevokeOperatorReadToken(ctx context.Context, req *commodorepb.AdminRevokeOperatorReadTokenRequest) (*commodorepb.AdminRevokeOperatorReadTokenResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.GetId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "id must be a UUID")
	}
	response := &commodorepb.AdminRevokeOperatorReadTokenResponse{}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		response.Changed = false
		_, txErr := commodoredb.New(tx).RevokeOperatorReadToken(ctx, commodoredb.RevokeOperatorReadTokenParams{RevokedBy: middleware.GetUserID(ctx), ID: id.String()})
		if errors.Is(txErr, sql.ErrNoRows) {
			return nil
		}
		if txErr != nil {
			return txErr
		}
		response.Changed = true
		return s.enqueueOperatorActionTx(ctx, tx, "operator_read_token", id.String(), &ipcpb.OperatorActionEvent{Action: "read_token_revoked"})
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_revoke_operator_read_token"), err,
			"Failed to revoke operator read token", status.Error(codes.Internal, "failed to revoke the read token"))
	}
	return response, nil
}

// ValidateOperatorReadToken reports whether a token may read scope now.
// Service credentials only.
func (s *CommodoreServer) ValidateOperatorReadToken(ctx context.Context, req *commodorepb.ValidateOperatorReadTokenRequest) (*commodorepb.ValidateOperatorReadTokenResponse, error) {
	if !strings.HasPrefix(req.GetToken(), operatorReadTokenPrefix) {
		return &commodorepb.ValidateOperatorReadTokenResponse{}, nil
	}
	q := commodoredb.New(s.db)
	row, err := q.FindUsableOperatorReadToken(ctx, commodoredb.FindUsableOperatorReadTokenParams{TokenHash: hashToken(req.GetToken()), Scope: req.GetScope()})
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ValidateOperatorReadTokenResponse{}, nil
	}
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "validate_operator_read_token"), err,
			"Failed to validate operator read token", status.Error(codes.Unavailable, "read token check unavailable"))
	}
	if row.TouchDue {
		if touchErr := q.TouchOperatorReadToken(ctx, row.ID); touchErr != nil {
			s.logger.WithError(touchErr).Warn("Failed to record the use of an operator read token")
		}
	}
	return &commodorepb.ValidateOperatorReadTokenResponse{Valid: true, TokenId: row.ID}, nil
}
