package grpc

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/stripe"
	"frameworks/api_billing/internal/verification"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// verificationCheckoutClient is the Stripe surface card verification uses.
type verificationCheckoutClient interface {
	CreateOrGetCustomer(ctx context.Context, info stripe.CustomerInfo) (*stripelib.Customer, error)
	CreateVerificationCheckoutSession(ctx context.Context, params stripe.VerificationCheckoutParams) (*stripelib.CheckoutSession, error)
}

// verificationPagePath is the web application's verification page, which
// card verification returns to.
const verificationPagePath = "/account/verify"

func (s *PurserServer) verificationService() *verification.Service {
	if s.billing != nil {
		return s.billing.Verification()
	}
	return verification.New(s.db, nil)
}

// GetTenantVerification returns the tenant's trust level.
func (s *PurserServer) GetTenantVerification(ctx context.Context, req *purserpb.GetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	if _, err := uuid.Parse(req.GetTenantId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	includeHistory := req.GetIncludeHistory()
	if includeHistory {
		if err := requireAssignmentOperator(ctx); err != nil {
			return nil, err
		}
	}
	state, err := s.verificationService().Get(ctx, req.GetTenantId(), includeHistory)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", req.GetTenantId()).Error("Tenant verification read failed")
		return nil, status.Error(codes.Unavailable, "tenant verification unavailable")
	}
	return tenantVerificationProto(state), nil
}

// StartCardVerification starts a setup-mode Stripe Checkout that saves a card
// without charging it.
func (s *PurserServer) StartCardVerification(ctx context.Context, req *purserpb.StartCardVerificationRequest) (*purserpb.StartCardVerificationResponse, error) {
	tenantID := req.GetTenantId()
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	state, err := s.verificationService().Get(ctx, tenantID, false)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "tenant verification unavailable")
	}
	if state.Verified {
		return nil, status.Error(codes.FailedPrecondition, "account is already verified")
	}
	if state.OperatorHold {
		return nil, status.Error(codes.FailedPrecondition, "account verification is on hold; contact support")
	}
	client, ok := s.stripeClient.(verificationCheckoutClient)
	if s.stripeClient == nil || !ok {
		return nil, status.Error(codes.FailedPrecondition, "card verification is not available")
	}
	if s.commodoreClient == nil {
		return nil, status.Error(codes.Unavailable, "account owner lookup unavailable")
	}
	successURL, cancelURL, err := verificationReturnURLs(appconfig.Runtime().WebAppURL, req.GetSuccessUrl(), req.GetCancelUrl())
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	// Commodore answers NotFound for an account whose users have no email: a
	// wallet account. Its Stripe customer is named after the tenant instead.
	owner, err := s.commodoreClient.GetTenantPrimaryUser(ctx, tenantID)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, status.Error(codes.Unavailable, "account owner lookup unavailable")
	}
	name := owner.GetName()
	if name == "" {
		name = owner.GetEmail()
	}
	if name == "" {
		name = "Tenant " + tenantID[:8]
	}
	customer, err := client.CreateOrGetCustomer(ctx, stripe.CustomerInfo{
		TenantID: tenantID, Email: owner.GetEmail(), Name: name, IdempotencyKey: "stripe-customer:" + tenantID,
	})
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Card verification customer lookup failed")
		return nil, status.Error(codes.Unavailable, "card verification is temporarily unavailable")
	}
	sess, err := client.CreateVerificationCheckoutSession(ctx, stripe.VerificationCheckoutParams{
		CustomerID: customer.ID, TenantID: tenantID, SuccessURL: successURL, CancelURL: cancelURL,
		IdempotencyKey: "stripe-account-verification:" + tenantID + ":" + uuid.NewString(),
	})
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Card verification checkout failed")
		return nil, status.Error(codes.Unavailable, "card verification is temporarily unavailable")
	}
	return &purserpb.StartCardVerificationResponse{CheckoutUrl: sess.URL, SessionId: sess.ID}, nil
}

// AdminSetTenantVerification verifies or unverifies a tenant by hand.
func (s *PurserServer) AdminSetTenantVerification(ctx context.Context, req *purserpb.AdminSetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	if err := requireAssignmentOperator(ctx); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "an audit reason is required")
	}
	actor := middleware.GetUserID(ctx)
	if actor == "" && middleware.IsServiceCall(ctx) {
		actor = "service"
	}
	outcome, err := s.verificationService().SetByOperator(ctx, tenantID, req.GetVerified(), actor, reason)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Operator tenant verification failed")
		return nil, status.Error(codes.Internal, "tenant verification could not be changed")
	}
	if outcome.Changed {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID, "verified": req.GetVerified(), "actor": actor, "reason": reason,
		}).Info("Operator changed tenant verification")
	}
	return s.GetTenantVerification(ctx, &purserpb.GetTenantVerificationRequest{TenantId: tenantID, IncludeHistory: true})
}

// verificationReturnURLs resolves where Stripe returns after card
// verification: a root-relative path or an absolute URL on the web
// application's origin, defaulting to the verification page.
func verificationReturnURLs(webappBase, requestedSuccess, requestedCancel string) (string, string, error) {
	if webappBase == "" {
		return "", "", fmt.Errorf("WEBAPP_PUBLIC_URL is required")
	}
	base, err := url.Parse(webappBase)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", "", fmt.Errorf("WEBAPP_PUBLIC_URL must be an absolute URL")
	}
	resolve := func(requested, outcome string) (string, error) {
		requested = strings.TrimSpace(requested)
		if requested == "" {
			return strings.TrimRight(base.String(), "/") + verificationPagePath + "?card=" + outcome, nil
		}
		parsed, parseErr := url.Parse(requested)
		if parseErr != nil {
			return "", fmt.Errorf("invalid return URL: %w", parseErr)
		}
		if parsed.IsAbs() {
			if parsed.Scheme != base.Scheme || parsed.Host != base.Host {
				return "", fmt.Errorf("return URL must use the web application origin")
			}
			return parsed.String(), nil
		}
		if !strings.HasPrefix(requested, "/") || strings.HasPrefix(requested, "//") {
			return "", fmt.Errorf("return URL must be absolute or root-relative")
		}
		return base.ResolveReference(parsed).String(), nil
	}
	success, err := resolve(requestedSuccess, "success")
	if err != nil {
		return "", "", err
	}
	cancel, err := resolve(requestedCancel, "cancelled")
	if err != nil {
		return "", "", err
	}
	return success, cancel, nil
}

func tenantVerificationProto(state verification.State) *purserpb.TenantVerification {
	out := &purserpb.TenantVerification{
		TenantId: state.TenantID, Verified: state.Verified, Method: state.Method,
		CardBrand: state.CardBrand, CardLast4: state.CardLast4, OperatorHold: state.OperatorHold,
		LastRefusal: state.LastRefusal,
	}
	if !state.VerifiedAt.IsZero() {
		out.VerifiedAt = timestamppb.New(state.VerifiedAt)
	}
	if !state.LastRefusalAt.IsZero() {
		out.LastRefusalAt = timestamppb.New(state.LastRefusalAt)
	}
	for _, event := range state.History {
		out.History = append(out.History, &purserpb.TenantVerificationEvent{
			Outcome: event.Outcome, Method: event.Method, ActorKind: event.ActorKind,
			ActorId: event.ActorID, Reason: event.Reason, CreatedAt: timestamppb.New(event.CreatedAt),
		})
	}
	return out
}

// AdminListTenantCardFingerprints returns the card fingerprints that verify or
// ever verified the tenant, for an operator blocking its identifiers.
func (s *PurserServer) AdminListTenantCardFingerprints(ctx context.Context, req *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error) {
	if err := requireAssignmentOperator(ctx); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	fingerprints, err := purserdb.New(s.db).ListTenantVerifiedCardFingerprints(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Reading tenant card fingerprints failed")
		return nil, status.Error(codes.Internal, "card fingerprints could not be read")
	}
	return &purserpb.AdminListTenantCardFingerprintsResponse{CardFingerprints: fingerprints}, nil
}

const defaultVerificationReviewLimit = 500

// AdminListTenantVerificationsWithoutEvidence lists the tenants recorded as
// verified by a paid tier that nobody paid for and no operator granted. It only
// reads; an operator decides with AdminSetTenantVerification.
func (s *PurserServer) AdminListTenantVerificationsWithoutEvidence(ctx context.Context, req *purserpb.AdminListTenantVerificationsWithoutEvidenceRequest) (*purserpb.AdminListTenantVerificationsWithoutEvidenceResponse, error) {
	if err := requireAssignmentOperator(ctx); err != nil {
		return nil, err
	}
	limit := req.GetLimit()
	if limit < 0 {
		return nil, status.Error(codes.InvalidArgument, "limit must not be negative")
	}
	if limit == 0 {
		limit = defaultVerificationReviewLimit
	}
	rows, err := purserdb.New(s.db).ListTenantVerificationsWithoutEvidence(ctx, limit)
	if err != nil {
		s.logger.WithError(err).Error("Listing tenant verifications without evidence failed")
		return nil, status.Error(codes.Internal, "tenant verifications could not be listed")
	}
	resp := &purserpb.AdminListTenantVerificationsWithoutEvidenceResponse{}
	for _, row := range rows {
		resp.Total = row.Total
		tenant := &purserpb.TenantVerificationWithoutEvidence{
			TenantId: row.TenantID, TierName: row.TierName, BillingModel: row.BillingModel,
			SubscriptionStatus: row.SubscriptionStatus, BalanceCents: row.BalanceCents, Closed: row.Closed,
		}
		if row.VerifiedAt.Valid {
			tenant.VerifiedAt = timestamppb.New(row.VerifiedAt.Time)
		}
		resp.Tenants = append(resp.Tenants, tenant)
	}
	s.logger.WithFields(logging.Fields{
		"operator": middleware.GetUserID(ctx), "tenants": resp.GetTotal(),
	}).Info("Listed tenant verifications without evidence")
	return resp, nil
}
