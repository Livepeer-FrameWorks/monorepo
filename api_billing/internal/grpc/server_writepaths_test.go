package grpc

import (
	"context"
	"database/sql"
	"errors"
	"frameworks/api_billing/internal/handlers"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type tierReconcileResult struct {
	eligible []string
	primary  string
}

type recordingTierReconciler struct {
	results []tierReconcileResult
	calls   []string
	revoked []string
}

func (r *recordingTierReconciler) OfficialClusterIDs(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}

func (r *recordingTierReconciler) Reconcile(_ context.Context, _ string, _ int32, tierName string) ([]string, string, error) {
	r.calls = append(r.calls, tierName)
	result := r.results[len(r.calls)-1]
	return result.eligible, result.primary, nil
}

func (r *recordingTierReconciler) RevokeDNSEntitlements(_ context.Context, tenantID string) error {
	r.revoked = append(r.revoked, tenantID)
	return nil
}

type recordingCommodoreCache struct {
	tenantID string
	reason   string
}

func (r *recordingCommodoreCache) TerminateTenantStreams(context.Context, string, string) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	panic("unexpected TerminateTenantStreams call")
}

func (r *recordingCommodoreCache) InvalidateTenantCache(_ context.Context, tenantID, reason string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	r.tenantID = tenantID
	r.reason = reason
	return &foghorncontrolpb.InvalidateTenantCacheResponse{}, nil
}

func (r *recordingCommodoreCache) GetTenantUserCount(context.Context, string) (*commodorepb.GetTenantUserCountResponse, error) {
	panic("unexpected GetTenantUserCount call")
}

func (r *recordingCommodoreCache) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	panic("unexpected GetTenantPrimaryUser call")
}

// PromoteToPaid moves a prepaid tenant to the default postpaid tier, carries the
// prepaid balance forward as credit, and returns the new tier level.
func TestPromoteToPaidDefaultTierCarriesCredit(t *testing.T) {
	s, mock := newReadServer(t, true)
	reconciler := &recordingTierReconciler{results: []tierReconcileResult{{eligible: []string{"cluster-paid"}, primary: "cluster-paid"}}}
	cache := &recordingCommodoreCache{}
	s.tierReconciler = reconciler
	s.commodoreClient = cache
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectBegin()
	expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, "stripe", "sub_ready", "billing@example.com", "Example Customer", []byte(`{"street":"Main 1","city":"Amsterdam","postal_code":"1000AA","country":"NL"}`))
	mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).
		WithArgs(false, "").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).AddRow("tier-paid", int32(2), "supporter", false, true))
	expectSelfServiceTier(mock, "tier-paid", 2, false, true, false)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectQuery(`UPDATE purser\.tenant_subscriptions\s+SET billing_model = 'postpaid'`).
		WithArgs("tier-paid", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("sub-1"))
	mock.ExpectCommit()
	expectCanonicalPromotion(mock, "tenant-1", "sub-1", "tier-paid", int32(2), "supporter", 1500)
	expectCanonicalTierReconcile(mock, "tenant-1", "tier-paid", int32(2), "supporter", "tier-paid")

	resp, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatalf("PromoteToPaid: %v", err)
	}
	if !resp.Success || resp.NewBillingModel != "postpaid" {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if resp.CreditBalanceCents != 1500 {
		t.Fatalf("CreditBalanceCents = %d, want 1500 (prepaid balance carried forward)", resp.CreditBalanceCents)
	}
	if resp.TierLevel != 2 || resp.SubscriptionId != "sub-1" {
		t.Fatalf("tier/sub mapping wrong: %+v", resp)
	}
	if len(resp.GetEligibleClusterIds()) != 1 || resp.GetEligibleClusterIds()[0] != "cluster-paid" || resp.GetPrimaryClusterId() != "cluster-paid" {
		t.Fatalf("cluster entitlements do not reflect canonical paid tier: %+v", resp)
	}
	if len(reconciler.calls) != 1 || reconciler.calls[0] != "supporter" {
		t.Fatalf("reconciled tiers = %v, want [supporter]", reconciler.calls)
	}
	if cache.tenantID != "tenant-1" || cache.reason != "tier_changed" {
		t.Fatalf("cache invalidation = %q/%q", cache.tenantID, cache.reason)
	}
}

func TestReconcileCanonicalTierClusterAccessRetriesSupersededWinner(t *testing.T) {
	s, mock := newReadServer(t, true)
	reconciler := &recordingTierReconciler{results: []tierReconcileResult{
		{eligible: []string{"cluster-old"}, primary: "cluster-old"},
		{eligible: []string{"cluster-new"}, primary: "cluster-new"},
	}}
	s.tierReconciler = reconciler
	expectCanonicalTierReconcile(mock, "tenant-1", "tier-old", int32(1), "free", "tier-new")
	expectCanonicalTierReconcile(mock, "tenant-1", "tier-new", int32(4), "production", "tier-new")

	eligible, primary, err := s.reconcileCanonicalTierClusterAccess(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("reconcileCanonicalTierClusterAccess: %v", err)
	}
	if len(eligible) != 1 || eligible[0] != "cluster-new" || primary != "cluster-new" {
		t.Fatalf("result = %v/%q, want canonical winner", eligible, primary)
	}
	if len(reconciler.calls) != 2 || reconciler.calls[0] != "free" || reconciler.calls[1] != "production" {
		t.Fatalf("reconciled tiers = %v", reconciler.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func expectCanonicalTierReconcile(mock sqlmock.Sqlmock, tenantID, tierID string, tierLevel int32, tierName, verifiedTierID string) {
	mock.ExpectQuery(`SELECT ts\.tier_id::text AS tier_id, COALESCE\(bt\.tier_level, 0\)::integer AS tier_level, bt\.tier_name`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"tier_id", "tier_level", "tier_name"}).AddRow(tierID, tierLevel, tierName))
	mock.ExpectQuery(`SELECT tier_id::text AS tier_id\s+FROM purser\.tenant_subscriptions`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"tier_id"}).AddRow(verifiedTierID))
}

func TestPromoteToPaidRequiresCompleteBillingDetails(t *testing.T) {
	s, mock := newReadServer(t, true)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectBegin()
	expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, "billing@example.com", nil, nil)
	mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).
		WithArgs(false, "").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).AddRow("tier-paid", int32(2), "supporter", false, true))
	expectSelfServiceTier(mock, "tier-paid", 2, false, true, false)
	mock.ExpectRollback()

	_, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// An explicit tier_id is honored only when active and postpaid-eligible
// (tier_level >= 1 and not the default prepaid tier).
func TestPromoteToPaidExplicitTierRejectsNonEligible(t *testing.T) {
	cases := []struct {
		name      string
		isPrepaid bool
		isActive  bool
		tierLevel int32
		wantCode  codes.Code
	}{
		{"inactive tier", false, false, 3, codes.FailedPrecondition},
		{"default-prepaid tier", true, true, 3, codes.FailedPrecondition},
		{"zero tier level", false, true, 0, codes.FailedPrecondition},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, mock := newReadServer(t, true)
			expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
			mock.ExpectBegin()
			expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, nil, nil, nil)
			mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).
				WithArgs(true, someTierID).
				WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).
					AddRow(someTierID, tc.tierLevel, someTierID, tc.isPrepaid, tc.isActive))
			expectSelfServiceTier(mock, someTierID, tc.tierLevel, tc.isPrepaid, tc.isActive, false)
			mock.ExpectRollback()

			tierID := someTierID
			_, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1", TierId: tierID})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("err = %v, want %v", err, tc.wantCode)
			}
		})
	}
}

func TestPromoteToPaidAllowsVerifiedFreePathWithoutBillingProfileOrProvider(t *testing.T) {
	s, mock := newReadServer(t, true)
	s.billing = handlers.NewService(s.db, s.logger, nil, nil, nil, nil, nil)
	s.commodoreClient = &freeTierIdentity{eligible: true}
	s.billing.SetFreeTierEligibilityReader(func(context.Context, string, handlers.FreeTierLimits) (bool, error) { return true, nil })
	expectFreeIdentityQuestion(mock)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectBegin()
	expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, nil, nil, nil)
	mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).
		WithArgs(true, someFreeTierID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).
			AddRow(someFreeTierID, int32(1), "free", false, true))
	expectSelfServiceTier(mock, someFreeTierID, 1, false, true, false)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectExec("-- name: BeginFreeMediaRecovery").WithArgs("tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`UPDATE purser\.tenant_subscriptions\s+SET billing_model = 'postpaid'`).
		WithArgs(someFreeTierID, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("sub-1"))
	mock.ExpectCommit()
	expectCanonicalPromotion(mock, "tenant-1", "sub-1", someFreeTierID, int32(1), "free", 1500)

	resp, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1", TierId: someFreeTierID})
	if err != nil || !resp.GetSuccess() || resp.GetCreditBalanceCents() != 1500 {
		t.Fatalf("free promotion = %+v, %v", resp, err)
	}
}

func expectCompleteBillingDetails(mock sqlmock.Sqlmock, tenantID string) {
	mock.ExpectQuery(`SELECT billing_email, billing_name, billing_company, tax_id, billing_address, updated_at`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_email", "billing_name", "billing_company", "tax_id", "billing_address", "updated_at", "presentment_currency", "customer_type", "tax_review_required"}).
			AddRow("billing@example.com", "Example Customer", "Example", nil, []byte(`{"street":"Main 1","city":"Amsterdam","postal_code":"1000AA","country":"NL"}`), time.Now(), "EUR", "unspecified", false))
}

func TestPromoteToPaidNotFoundAndAlreadyPostpaid(t *testing.T) {
	t.Run("no subscription", func(t *testing.T) {
		s, mock := newReadServer(t, true)
		mock.ExpectQuery(`SELECT billing_model, status, billing_email`).WithArgs("tenant-x").WillReturnError(sqlmockNoRows())
		mock.ExpectBegin()
		mock.ExpectQuery(`LockTenantSubscriptionForProviderChange`).
			WithArgs("tenant-x").
			WillReturnError(sqlmockNoRows())
		mock.ExpectRollback()
		_, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-x"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("err = %v, want NotFound", err)
		}
	})
	t.Run("retired postpaid tier is idempotent", func(t *testing.T) {
		s, mock := newReadServer(t, true)
		expectPrepaidPhaseRead(mock, "tenant-1", "postpaid")
		mock.ExpectBegin()
		expectLockedPromotionSubscription(mock, "tenant-1", "postpaid", someFreeTierID, nil, nil, nil, nil, nil)
		mock.ExpectCommit()
		expectCanonicalPromotion(mock, "tenant-1", "sub-1", someFreeTierID, int32(1), "free", 1500)
		response, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1"})
		if err != nil || !response.GetSuccess() {
			t.Fatalf("response=%+v err=%v", response, err)
		}
	})
}

// expectPrepaidPhaseRead expects the read of the subscription facts that decide
// whether a switch to postpaid closes a prepaid phase. The period starts at the
// database clock's now, so a prepaid subscription has no phase to close.
func expectPrepaidPhaseRead(mock sqlmock.Sqlmock, tenantID, model string) {
	periodStart := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT billing_model, status, billing_email,\s+billing_period_start, billing_period_end`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{
			"billing_model", "status", "billing_email", "billing_period_start", "billing_period_end", "mollie_next_payment_date",
			"stripe_subscription_id", "mollie_subscription_id", "database_now",
		}).AddRow(model, "active", nil, periodStart, periodStart.AddDate(0, 1, 0), nil, nil, nil, periodStart))
}

func expectLockedPromotionSubscription(mock sqlmock.Sqlmock, tenantID, model, tierID string, paymentMethod, stripeSubscription, email, name, address any) {
	expectProviderSubscriptionLock(mock, tenantID)
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenantID).WillReturnError(sqlmockNoRows())
	mock.ExpectQuery("HasPendingTierUpgrade").WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	if address == nil {
		address = []byte(`{}`)
	}
	mock.ExpectQuery(`SELECT id::text AS id, billing_model, tier_id::text AS tier_id, payment_method`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "billing_model", "tier_id", "payment_method", "stripe_subscription_id", "mollie_subscription_id",
			"billing_email", "billing_name", "billing_address",
		}).AddRow("sub-1", model, tierID, paymentMethod, stripeSubscription, nil, email, name, address))
}

func expectCanonicalPromotion(mock sqlmock.Sqlmock, tenantID, subscriptionID, tierID string, tierLevel int32, tierName string, balance int64) {
	mock.ExpectQuery(`SELECT subscription.id::text AS subscription_id, subscription.billing_model`).WithArgs("EUR", tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "billing_model", "tier_id", "tier_level", "tier_name", "balance_cents"}).
			AddRow(subscriptionID, "postpaid", tierID, tierLevel, tierName, balance))
}

func TestPromoteToPaidEmptyTenantGuard(t *testing.T) {
	s := newGuardServer(t)
	_, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

// UpdateBillingDetails builds a dynamic UPDATE from the supplied fields, then
// re-reads via GetBillingDetails. A successful update echoes the new details.
func TestUpdateBillingDetailsAppliesAndRereads(t *testing.T) {
	s, mock := newReadServer(t, true)
	now := time.Now()
	const tenantID = "90000000-0000-4000-8000-000000000002"

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"presentment_currency", "presentment_locked"}).AddRow("USD", false))
	expectBillingDetailsBeforeUpdate(mock, tenantID, "old@example.com")
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectDomainEvent(mock, "billing.details_updated", tenantID)
	mock.ExpectCommit()
	// trailing GetBillingDetails read
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_email", "billing_name", "billing_company", "tax_id", "billing_address", "updated_at", "presentment_currency", "customer_type", "tax_review_required"}).
			AddRow("new@example.com", nil, nil, nil, []byte(`{}`), now, "USD", "unspecified", false))

	email := "new@example.com"
	resp, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{TenantId: tenantID, Email: &email})
	if err != nil {
		t.Fatalf("UpdateBillingDetails: %v", err)
	}
	if resp.Email != "new@example.com" {
		t.Fatalf("echoed email = %q", resp.Email)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// Re-sending the stored value changes nothing, so no billing.details_updated
// event is written.
func TestUpdateBillingDetailsUnchangedWritesNoEvent(t *testing.T) {
	s, mock := newReadServer(t, true)
	const tenantID = "90000000-0000-4000-8000-000000000003"

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"presentment_currency", "presentment_locked"}).AddRow("USD", false))
	expectBillingDetailsBeforeUpdate(mock, tenantID, "same@example.com")
	mock.ExpectExec(`UPDATE purser\.tenant_subscriptions`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"billing_email", "billing_name", "billing_company", "tax_id", "billing_address", "updated_at", "presentment_currency", "customer_type", "tax_review_required"}).
			AddRow("same@example.com", nil, nil, nil, []byte(`{}`), time.Now(), "USD", "unspecified", false))

	email := "same@example.com"
	if _, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{TenantId: tenantID, Email: &email}); err != nil {
		t.Fatalf("UpdateBillingDetails: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// An invalid ISO country code must be rejected before any DB write.
func TestUpdateBillingDetailsInvalidCountry(t *testing.T) {
	s := newGuardServer(t)
	_, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{
		TenantId: "tenant-1",
		Address:  &purserpb.BillingAddress{Country: "Nowhere"},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

// With no mutable fields the handler short-circuits to a plain read.
func TestUpdateBillingDetailsNoFieldsDelegatesToRead(t *testing.T) {
	s, mock := newReadServer(t, true)
	now := time.Now()
	mock.ExpectQuery(`FROM purser\.tenant_subscriptions`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"billing_email", "billing_name", "billing_company", "tax_id", "billing_address", "updated_at", "presentment_currency", "customer_type", "tax_review_required"}).
			AddRow("a@b.com", nil, nil, nil, []byte(`{}`), now, "USD", "unspecified", false))

	resp, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatalf("UpdateBillingDetails: %v", err)
	}
	if resp.Email != "a@b.com" {
		t.Fatalf("delegated read email = %q", resp.Email)
	}
}

func TestUpdateBillingDetailsNotFound(t *testing.T) {
	s, mock := newReadServer(t, true)
	email := "x@y.com"
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs("tenant-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	_, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{TenantId: "tenant-1", Email: &email})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

// A billing country that would change a locked presentment currency refuses
// the whole update before any write.
func TestUpdateBillingDetailsRefusesLockedPresentmentCurrency(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"presentment_currency", "presentment_locked"}).AddRow("EUR", true))
	expectBillingDetailsBeforeUpdate(mock, "tenant-1", "billing@example.com")
	mock.ExpectRollback()
	_, err := s.UpdateBillingDetails(context.Background(), &purserpb.UpdateBillingDetailsRequest{
		TenantId: "tenant-1",
		Address:  &purserpb.BillingAddress{Street: "1 Main St", City: "Austin", PostalCode: "78701", Country: "US"},
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "PRESENTMENT_CURRENCY_LOCKED") {
		t.Fatalf("err = %v, want FailedPrecondition PRESENTMENT_CURRENCY_LOCKED", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// InitializePrepaidAccount atomically creates a prepaid subscription + a
// zero-balance prepaid_balances row, then reads back the (possibly pre-existing)
// IDs after commit.
func TestInitializePrepaidAccountHappyPath(t *testing.T) {
	s, mock := newReadServer(t, true)
	tierID := "81000000-0000-4000-8000-000000000001"
	subID := "82000000-0000-4000-8000-000000000001"
	balID := "83000000-0000-4000-8000-000000000001"

	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.billing_tiers\s+WHERE \(`).WithArgs(true).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(tierID, int32(1), "payg"))
	mock.ExpectExec(`INSERT INTO purser\.tenant_subscriptions`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser\.prepaid_balances`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT ts\.id AS subscription_id, pb\.id AS balance_id`).
		WithArgs("EUR", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "balance_id", "tier_level", "tier_name"}).AddRow(subID, balID, int32(1), "payg"))

	resp, err := s.InitializePrepaidAccount(context.Background(), &purserpb.InitializePrepaidAccountRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatalf("InitializePrepaidAccount: %v", err)
	}
	if resp.SubscriptionId != subID || resp.BalanceId != balID || resp.TierLevel != 1 {
		t.Fatalf("response mapping wrong: %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

func TestInitializePrepaidAccountReportsSubscriptionThatWonConcurrentProvisioning(t *testing.T) {
	s, mock := newReadServer(t, true)
	tierID := "81000000-0000-4000-8000-000000000002"
	subID := "82000000-0000-4000-8000-000000000002"
	balID := "83000000-0000-4000-8000-000000000002"
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.billing_tiers\s+WHERE \(`).WithArgs(true).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(tierID, int32(0), "payg"))
	mock.ExpectExec(`INSERT INTO purser\.tenant_subscriptions`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO purser\.prepaid_balances`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT ts\.id AS subscription_id, pb\.id AS balance_id`).
		WithArgs("EUR", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "balance_id", "tier_level", "tier_name"}).AddRow(subID, balID, int32(1), "free"))

	resp, err := s.InitializePrepaidAccount(context.Background(), &purserpb.InitializePrepaidAccountRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetSubscriptionId() != subID || resp.GetTierLevel() != 1 {
		t.Fatalf("response did not report canonical winner: %+v", resp)
	}
}

// No configured default prepaid tier is a precondition failure, not a silent
// account with a missing tier.
func TestInitializePrepaidAccountNoDefaultTier(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.billing_tiers\s+WHERE \(`).WithArgs(true).
		WillReturnError(sqlmockNoRows())
	mock.ExpectRollback()

	_, err := s.InitializePrepaidAccount(context.Background(), &purserpb.InitializePrepaidAccountRequest{TenantId: "tenant-1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
}

func TestInitializePostpaidAccountHappyPath(t *testing.T) {
	s, mock := newReadServer(t, true)
	tierID := "81000000-0000-4000-8000-000000000003"
	subID := "82000000-0000-4000-8000-000000000003"
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.billing_tiers\s+WHERE \(`).WithArgs(false).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(tierID, int32(2), "free"))
	mock.ExpectExec(`INSERT INTO purser\.tenant_subscriptions`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT ts\.id AS subscription_id, COALESCE\(bt\.tier_level, 0\)::integer AS tier_level`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(subID, int32(2), "free"))

	resp, err := s.InitializePostpaidAccount(context.Background(), &purserpb.InitializePostpaidAccountRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatalf("InitializePostpaidAccount: %v", err)
	}
	if resp.SubscriptionId != subID || resp.TierLevel != 2 {
		t.Fatalf("response mapping wrong: %+v", resp)
	}
}

func TestEnsureFreeAccountReportsSubscriptionThatWonConcurrentProvisioning(t *testing.T) {
	s, mock := newReadServer(t, true)
	tierID := "81000000-0000-4000-8000-000000000004"
	subID := "82000000-0000-4000-8000-000000000004"
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.billing_tiers\s+WHERE \(`).WithArgs(false).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(tierID, int32(1), "free"))
	mock.ExpectExec(`INSERT INTO purser\.tenant_subscriptions`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT ts\.id AS subscription_id, COALESCE\(bt\.tier_level, 0\)::integer AS tier_level`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name"}).AddRow(subID, int32(0), "payg"))

	resp, err := s.EnsureFreeAccount(context.Background(), &purserpb.InitializePostpaidAccountRequest{TenantId: "tenant-1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetSubscriptionId() != subID || resp.GetTierLevel() != 0 {
		t.Fatalf("response did not report canonical winner: %+v", resp)
	}
}

func TestInitializeAccountEmptyTenantGuards(t *testing.T) {
	s := newGuardServer(t)
	if _, err := s.InitializePrepaidAccount(context.Background(), &purserpb.InitializePrepaidAccountRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("prepaid: err = %v, want InvalidArgument", err)
	}
	if _, err := s.InitializePostpaidAccount(context.Background(), &purserpb.InitializePostpaidAccountRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("postpaid: err = %v, want InvalidArgument", err)
	}
}

// UpdateSubscription refuses tier_id changes (those go through ChangeBillingTier)
// and only accepts an idempotent re-state of the current tier.
func TestUpdateSubscriptionTierGuards(t *testing.T) {
	t.Run("mismatch rejected", func(t *testing.T) {
		s, mock := newReadServer(t, true)
		mock.ExpectQuery(`SELECT tier_id::text AS tier_id\s+FROM purser\.tenant_subscriptions\s+WHERE tenant_id = \$1::text::uuid`).
			WithArgs("tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"tier_id"}).AddRow("92000000-0000-4000-8000-000000000001"))
		other := "92000000-0000-4000-8000-000000000002"
		_, err := s.UpdateSubscription(serviceTestContext(), &purserpb.UpdateSubscriptionRequest{TenantId: "tenant-1", TierId: &other})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("err = %v, want FailedPrecondition", err)
		}
	})
	t.Run("subscription not found", func(t *testing.T) {
		s, mock := newReadServer(t, true)
		mock.ExpectQuery(`SELECT tier_id::text AS tier_id\s+FROM purser\.tenant_subscriptions`).
			WithArgs("tenant-x").
			WillReturnError(sqlmockNoRows())
		tid := "tier-any"
		_, err := s.UpdateSubscription(serviceTestContext(), &purserpb.UpdateSubscriptionRequest{TenantId: "tenant-x", TierId: &tid})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("err = %v, want NotFound", err)
		}
	})
	t.Run("empty tenant", func(t *testing.T) {
		s := newGuardServer(t)
		_, err := s.UpdateSubscription(context.Background(), &purserpb.UpdateSubscriptionRequest{})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("err = %v, want InvalidArgument", err)
		}
	})
}

func TestUpdateSubscriptionBindsTenantAndProtectsCustomTerms(t *testing.T) {
	s := newGuardServer(t)
	tenantCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	tenantCtx = context.WithValue(tenantCtx, ctxkeys.KeyTenantID, "tenant-1")
	if _, err := s.UpdateSubscription(tenantCtx, &purserpb.UpdateSubscriptionRequest{
		TenantId: "tenant-2", BillingEmail: proto.String("attacker@example.com"),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-tenant update error = %v, want PermissionDenied", err)
	}
	if _, err := s.UpdateSubscription(tenantCtx, &purserpb.UpdateSubscriptionRequest{
		TenantId: "tenant-1", CustomFeatures: &purserpb.BillingFeatures{ProcessingCustomizable: true},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("custom terms error = %v, want PermissionDenied", err)
	}
	operatorCtx := context.WithValue(tenantCtx, ctxkeys.KeyPlatformOperator, true)
	// An operator passes the authorization checks; the guard server has no
	// storage, so reaching the repository proves it was not denied here.
	if _, err := s.UpdateSubscription(operatorCtx, &purserpb.UpdateSubscriptionRequest{
		TenantId: "tenant-2", CustomFeatures: &purserpb.BillingFeatures{ProcessingCustomizable: true},
	}); status.Code(err) == codes.PermissionDenied {
		t.Fatalf("platform operator was denied: %v", err)
	}
}

// A tenant owner who reaches Purser directly cannot rewrite the billing state
// of their own subscription: status, payment method and billing period belong
// to Purser's billing flows, services and platform operators.
func TestUpdateSubscriptionBillingStateNeedsServiceOrOperator(t *testing.T) {
	s := newGuardServer(t)
	ownerCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ownerCtx = context.WithValue(ownerCtx, ctxkeys.KeyTenantID, "tenant-1")
	now := timestamppb.Now()
	for name, req := range map[string]*purserpb.UpdateSubscriptionRequest{
		"status":               {TenantId: "tenant-1", Status: proto.String("active")},
		"payment method":       {TenantId: "tenant-1", PaymentMethod: proto.String("stripe")},
		"billing period start": {TenantId: "tenant-1", BillingPeriodStart: now},
		"billing period end":   {TenantId: "tenant-1", BillingPeriodEnd: now},
	} {
		if _, err := s.UpdateSubscription(ownerCtx, req); status.Code(err) != codes.PermissionDenied {
			t.Errorf("owner sets %s: %v, want PermissionDenied", name, err)
		}
		for caller, ctx := range map[string]context.Context{
			"operator": context.WithValue(ownerCtx, ctxkeys.KeyPlatformOperator, true),
			"service":  context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service"),
		} {
			if _, err := s.UpdateSubscription(ctx, req); status.Code(err) == codes.PermissionDenied {
				t.Errorf("%s sets %s: denied: %v", caller, name, err)
			}
		}
	}
}

func expectSelfServiceTier(mock sqlmock.Sqlmock, tierID string, level int32, prepaid, active, enterprise bool) {
	mock.ExpectQuery("GetTierForBillingChange").WithArgs(tierID).WillReturnRows(sqlmock.NewRows([]string{"tier_level", "tier_name", "is_default_prepaid", "is_active", "is_enterprise"}).AddRow(level, "catalog-tier", prepaid, active, enterprise))
}

func expectSelfServiceCheckout(mock sqlmock.Sqlmock, tenantID, tierID, provider string) {
	expectSelfServiceTier(mock, tierID, 2, false, true, false)
	mock.ExpectQuery("SelfServiceAdvanceTierChange").WithArgs(tenantID, tierID).WillReturnRows(sqlmock.NewRows([]string{"changing"}).AddRow(false))
	mock.ExpectQuery("GetSelfServiceNativeSubscriptions").WithArgs(tenantID).WillReturnRows(sqlmock.NewRows([]string{"stripe_id", "mollie_id", "paid_cancellation_term"}).AddRow("", "", false))
}

// expectFreeIdentityQuestion is the first round of a promotion to Free: it ends
// without a change, because the identity is asked outside the transaction.
func expectFreeIdentityQuestion(mock sqlmock.Sqlmock) {
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectBegin()
	expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, nil, nil, nil)
	mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).WithArgs(true, someFreeTierID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).AddRow(someFreeTierID, int32(1), "free", false, true))
	expectSelfServiceTier(mock, someFreeTierID, 1, false, true, false)
	mock.ExpectRollback()
}

func expectFreeChoiceProof(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("-- name: FreeTierChoiceHasFinancialHold").WithArgs("tenant-1").WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(false))
	mock.ExpectQuery("-- name: ListTierEntitlements").WithArgs(someFreeTierID).WillReturnRows(sqlmock.NewRows([]string{"key", "value"}).AddRow("storage_limit_gb", "10").AddRow("recording_retention_days", "30"))
	mock.ExpectQuery("-- name: ListSubscriptionEntitlementOverrides").WithArgs("sub-1").WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
}

func TestPromoteToFreeDoesNotRequirePhysicalMediaEligibility(t *testing.T) {
	s, mock := newReadServer(t, true)
	s.billing = handlers.NewService(s.db, s.logger, nil, nil, nil, nil, nil)
	s.commodoreClient = &freeTierIdentity{eligible: true}
	s.billing.SetFreeTierEligibilityReader(func(context.Context, string, handlers.FreeTierLimits) (bool, error) {
		t.Fatal("stored media blocked explicit Free choice")
		return false, errors.New("unavailable")
	})
	expectFreeIdentityQuestion(mock)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectBegin()
	expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, nil, nil, nil)
	mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).WithArgs(true, someFreeTierID).WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).AddRow(someFreeTierID, int32(1), "free", false, true))
	expectSelfServiceTier(mock, someFreeTierID, 1, false, true, false)
	expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
	mock.ExpectExec("-- name: BeginFreeMediaRecovery").WithArgs("tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`UPDATE purser\.tenant_subscriptions\s+SET billing_model = 'postpaid'`).WithArgs(someFreeTierID, "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("sub-1"))
	mock.ExpectCommit()
	expectCanonicalPromotion(mock, "tenant-1", "sub-1", someFreeTierID, int32(1), "free", -79)
	response, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1", TierId: someFreeTierID})
	if err != nil || !response.GetSuccess() || response.GetCreditBalanceCents() != -79 {
		t.Fatalf("Free lost debt or required media deletion: %+v %v", response, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
