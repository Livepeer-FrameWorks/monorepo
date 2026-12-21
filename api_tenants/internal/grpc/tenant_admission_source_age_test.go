package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// An answer Purser served from its own last-good store arrives already old.
// Quartermaster's last-good window counts from Purser's database read, so the
// two caches' windows do not add up during an outage.
func TestTenantAdmissionCacheAgesLastGoodFromPurserRead(t *testing.T) {
	const lastGoodFor = 200 * time.Millisecond
	var reply *purserpb.GetTenantAdmissionStatusResponse
	var replyErr error
	admission := newTenantAdmissionCache(func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
		return reply, replyErr
	}, 10*time.Millisecond, lastGoodFor)

	reply = &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "postpaid", ReadAt: timestamppb.New(time.Now().Add(-lastGoodFor + 50*time.Millisecond))}
	if _, err := admission.status(context.Background(), "tenant"); err != nil {
		t.Fatalf("first answer: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	reply, replyErr = nil, status.Error(codes.Unavailable, "purser down")
	if resp, err := admission.status(context.Background(), "tenant"); err == nil {
		t.Fatalf("outage answered %+v from an answer Purser read %s ago, want no last-good past %s", resp, time.Since(resp.GetReadAt().AsTime()), lastGoodFor)
	}
}

// ValidateTenant hands Bridge the time Purser read the billing fields.
func TestValidateTenantCarriesPurserReadTime(t *testing.T) {
	readAt := timestamppb.New(time.Now().Add(-3 * time.Minute))
	admission := newTenantAdmissionCache(func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
		return &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "prepaid", ReadAt: readAt}, nil
	}, time.Minute, time.Minute)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	server.tenantAdmission = admission
	mock.ExpectQuery(`FROM quartermaster\.tenants\s+WHERE id = \$1`).WithArgs("tenant").
		WillReturnRows(sqlmock.NewRows([]string{"name", "is_active", "rate_limit_per_minute", "rate_limit_burst", "operator_suspended"}).
			AddRow("Tenant", true, int32(60), int32(120), false))
	resp, err := server.ValidateTenant(serviceCtx(), &quartermasterpb.ValidateTenantRequest{TenantId: "tenant"})
	if err != nil || resp.GetBillingReadAt() == nil || !resp.GetBillingReadAt().AsTime().Equal(readAt.AsTime()) {
		t.Fatalf("ValidateTenant = %+v, %v; want billing_read_at %v", resp, err, readAt.AsTime())
	}
}

// ValidateTenant hands connected media admission the tenant's trust level.
func TestValidateTenantCarriesAccountUnverified(t *testing.T) {
	for _, unverified := range []bool{true, false} {
		admission := newTenantAdmissionCache(func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
			return &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "postpaid", TierName: "free", AccountUnverified: unverified}, nil
		}, time.Minute, time.Minute)
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
		if err != nil {
			t.Fatal(err)
		}
		server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
		server.tenantAdmission = admission
		mock.ExpectQuery(`FROM quartermaster\.tenants\s+WHERE id = \$1`).WithArgs("tenant").
			WillReturnRows(sqlmock.NewRows([]string{"name", "is_active", "rate_limit_per_minute", "rate_limit_burst", "operator_suspended"}).
				AddRow("Tenant", true, int32(60), int32(120), false))
		resp, err := server.ValidateTenant(serviceCtx(), &quartermasterpb.ValidateTenantRequest{TenantId: "tenant"})
		_ = db.Close()
		if err != nil || resp.GetAccountUnverified() != unverified {
			t.Fatalf("ValidateTenant = %+v, %v; want account_unverified %v", resp, err, unverified)
		}
	}
}
