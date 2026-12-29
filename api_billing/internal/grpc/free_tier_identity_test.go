package grpc

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_billing/internal/handlers"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// freeTierIdentity answers Commodore's primary-user proof for Free promotion.
type freeTierIdentity struct {
	eligible bool
	err      error
}

func (f *freeTierIdentity) TerminateTenantStreams(context.Context, string, string) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	panic("unexpected TerminateTenantStreams call")
}

func (f *freeTierIdentity) InvalidateTenantCache(context.Context, string, string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	return &foghorncontrolpb.InvalidateTenantCacheResponse{}, nil
}

func (f *freeTierIdentity) GetTenantUserCount(context.Context, string) (*commodorepb.GetTenantUserCountResponse, error) {
	panic("unexpected GetTenantUserCount call")
}

func (f *freeTierIdentity) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &commodorepb.GetTenantPrimaryUserResponse{Email: "owner@example.test", FreeTierEligible: f.eligible}, nil
}

// Purser refuses a move onto Free without a verified identity whichever
// caller asks, before the subscription row changes.
func TestPromoteToFreeRequiresVerifiedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity handlers.CommodoreClient
		code     codes.Code
	}{
		{"unverified identity", &freeTierIdentity{}, codes.FailedPrecondition},
		{"tenant without users", &freeTierIdentity{err: status.Error(codes.NotFound, "no users")}, codes.FailedPrecondition},
		{"commodore unavailable", &freeTierIdentity{err: status.Error(codes.Unavailable, "down")}, codes.Unavailable},
		{"no commodore client", nil, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock := newReadServer(t, true)
			s.billing = handlers.NewService(s.db, s.logger, nil, nil, nil, nil, nil)
			s.billing.SetFreeTierEligibilityReader(func(context.Context, string, handlers.FreeTierLimits) (bool, error) {
				return false, errors.New("media proof is not the Free choice gate")
			})
			if tc.identity != nil {
				s.commodoreClient = tc.identity
			}
			expectPrepaidPhaseRead(mock, "tenant-1", "prepaid")
			mock.ExpectBegin()
			expectLockedPromotionSubscription(mock, "tenant-1", "prepaid", somePrepaidTierID, nil, nil, nil, nil, nil)
			mock.ExpectQuery(`SELECT id::text AS id, tier_level, tier_name, is_default_prepaid, is_active`).WithArgs(true, someFreeTierID).WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "tier_name", "is_default_prepaid", "is_active"}).AddRow(someFreeTierID, int32(1), "free", false, true))
			expectSelfServiceTier(mock, someFreeTierID, 1, false, true, false)
			mock.ExpectRollback()

			_, err := s.PromoteToPaid(context.Background(), &purserpb.PromoteToPaidRequest{TenantId: "tenant-1", TierId: someFreeTierID})
			if status.Code(err) != tc.code {
				t.Fatalf("Free promotion err = %v, want %s", err, tc.code)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
