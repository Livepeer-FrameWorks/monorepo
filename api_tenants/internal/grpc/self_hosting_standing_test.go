package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeTenantMailbox struct {
	verified bool
	err      error
}

func (f fakeTenantMailbox) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	// Free eligibility alone, which a throwaway mailbox also has, is not enough.
	return &commodorepb.GetTenantPrimaryUserResponse{FreeTierEligible: true, VerifiedMailbox: f.verified}, nil
}

func admissionAnswer(unverified bool, err error) *tenantAdmissionCache {
	return newTenantAdmissionCache(func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
		if err != nil {
			return nil, err
		}
		return &purserpb.GetTenantAdmissionStatusResponse{AccountUnverified: unverified}, nil
	}, time.Minute, time.Minute)
}

// goodStanding lets a tenant actor create clusters and enrollment tokens.
func goodStanding(s *QuartermasterServer) *QuartermasterServer {
	s.tenantMailbox = fakeTenantMailbox{verified: true}
	return s
}

func TestSelfHostingNeedsAPaymentOrAVerifiedMailbox(t *testing.T) {
	down := errors.New("connection refused")
	noUser := status.Error(codes.NotFound, "no users found for tenant")
	for name, tc := range map[string]struct {
		admission *tenantAdmissionCache
		mailbox   tenantMailboxClient
		want      codes.Code
	}{
		"neither":                            {admissionAnswer(true, nil), fakeTenantMailbox{}, codes.FailedPrecondition},
		"no user row":                        {admissionAnswer(true, nil), fakeTenantMailbox{err: noUser}, codes.FailedPrecondition},
		"payment only":                       {admissionAnswer(false, nil), fakeTenantMailbox{}, codes.OK},
		"mailbox only":                       {admissionAnswer(true, nil), fakeTenantMailbox{verified: true}, codes.OK},
		"billing down, mailbox verified":     {admissionAnswer(true, down), fakeTenantMailbox{verified: true}, codes.OK},
		"billing down, mailbox missing":      {admissionAnswer(true, down), fakeTenantMailbox{}, codes.Unavailable},
		"payment missing, mailbox down":      {admissionAnswer(true, nil), fakeTenantMailbox{err: down}, codes.Unavailable},
		"payment missing, no mailbox client": {admissionAnswer(true, nil), nil, codes.Unavailable},
		"no clients":                         {nil, nil, codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s := &QuartermasterServer{logger: logrus.New(), tenantAdmission: tc.admission, tenantMailbox: tc.mailbox}
			if got := status.Code(s.requireSelfHostingStanding(tenantCtx("tenant-1", "owner"), "tenant-1")); got != tc.want {
				t.Fatalf("standing = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSelfHostingStandingDoesNotLimitServicesOrOperators(t *testing.T) {
	s := &QuartermasterServer{logger: logrus.New()}
	operator := context.WithValue(tenantCtx("tenant-1", "owner"), ctxkeys.KeyPlatformOperator, true)
	for name, ctx := range map[string]context.Context{"service": serviceCtx(), "operator": operator} {
		if err := s.requireSelfHostingStanding(ctx, "tenant-1"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// Each public way to a cluster or an edge token refuses before it writes.
func TestTenantWithoutStandingCannotSelfHost(t *testing.T) {
	calls := map[string]func(*QuartermasterServer, context.Context) error{
		"EnableSelfHosting": func(s *QuartermasterServer, ctx context.Context) error {
			_, err := s.EnableSelfHosting(ctx, &quartermasterpb.EnableSelfHostingRequest{TenantId: "tenant-1", ClusterName: "Edge"})
			return err
		},
		"CreatePrivateCluster": func(s *QuartermasterServer, ctx context.Context) error {
			_, err := s.CreatePrivateCluster(ctx, &quartermasterpb.CreatePrivateClusterRequest{TenantId: "tenant-1", ClusterName: "Edge"})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			srv.tenantAdmission, srv.tenantMailbox = admissionAnswer(true, nil), fakeTenantMailbox{}
			if err := call(srv, tenantCtx("tenant-1", "owner")); status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != selfHostingNeedsStanding {
				t.Fatalf("answer = %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
