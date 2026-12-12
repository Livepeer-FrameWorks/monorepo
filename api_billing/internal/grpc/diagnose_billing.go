package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/handlers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *PurserServer) DiagnoseBilling(ctx context.Context, req *purserpb.DiagnoseBillingRequest) (*purserpb.DiagnoseBillingResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	data, err := purserdb.New(s.db).GetBillingDiagnosis(ctx, tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "tenant subscription not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read billing diagnosis: %v", err)
	}
	out := &purserpb.DiagnoseBillingResponse{}
	if err = protojson.Unmarshal(data, out); err != nil {
		return nil, status.Errorf(codes.Internal, "decode billing diagnosis: %v", err)
	}
	// The existing recovery reader attributes callbacks through durable tenant metadata.
	pending, err := s.AdminListCheckoutRecovery(ctx, &purserpb.AdminListCheckoutRecoveryRequest{TenantId: tenant.String(), Limit: 20})
	if err != nil {
		return nil, err
	}
	out.PendingWebhooks = pending.GetItems()
	for _, item := range out.PendingWebhooks {
		item.LastError = ""
	}
	out.PendingWebhooksHasMore = pending.GetHasMore()
	return out, nil
}

func (s *PurserServer) DiagnoseWallets(ctx context.Context, _ *purserpb.DiagnoseWalletsRequest) (*purserpb.DiagnoseWalletsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	if s.walletDiagnosis == nil {
		return nil, status.Error(codes.Unavailable, "wallet reporting unavailable")
	}
	result, err := s.walletDiagnosis(ctx)
	if err != nil {
		s.logger.WithError(err).Error("Could not read wallet diagnostics")
		return nil, status.Error(codes.Unavailable, "could not read wallet diagnostics")
	}
	return result, nil
}

func (s *PurserServer) DiagnoseX402(ctx context.Context, req *purserpb.DiagnoseX402Request) (*purserpb.DiagnoseX402Response, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	seconds := req.GetWindowSeconds()
	if seconds < 1 || seconds > 7*24*60*60 {
		return nil, status.Error(codes.InvalidArgument, "x402 activity window must be between 1 second and 7 days")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database unavailable")
	}
	since := time.Now().Add(-time.Duration(seconds) * time.Second)
	q := purserdb.New(s.db)
	payments, err := q.ListOperatorX402Payments(ctx, since)
	if err != nil {
		s.logger.WithError(err).Error("Could not read operator x402 payment counts")
		return nil, status.Error(codes.Unavailable, "could not read x402 payments")
	}
	deposits, err := q.ListOperatorPendingNativeDeposits(ctx)
	if err != nil {
		s.logger.WithError(err).Error("Could not read operator native deposit counts")
		return nil, status.Error(codes.Unavailable, "could not read pending native deposits")
	}
	result := &purserpb.DiagnoseX402Response{Since: timestamppb.New(since)}
	for _, payment := range payments {
		result.Payments = append(result.Payments, &purserpb.CryptoDiagnosticCount{Network: payment.Network,
			Status: payment.Status, Count: payment.PaymentCount, AmountCents: payment.AmountCents})
	}
	for _, deposit := range deposits {
		result.PendingNativeDeposits = append(result.PendingNativeDeposits, &purserpb.CryptoDiagnosticCount{
			Network: deposit.Network, Status: deposit.Status, Count: deposit.DepositCount})
	}
	result.AuthorizationConflictsSinceStart, result.UnderpaymentsSinceStart, result.OverpaymentsSinceStart,
		result.CryptoRpcDisagreementsSinceStart = handlers.CryptoDiagnosticCounters()
	return result, nil
}
