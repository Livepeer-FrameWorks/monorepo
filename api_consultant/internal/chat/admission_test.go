package chat

import (
	"context"
	"testing"

	"frameworks/api_consultant/internal/metering"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
)

type unverifiedWallet struct{}

func (unverifiedWallet) GetTenantAdmissionStatus(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return &purserpb.GetTenantAdmissionStatusResponse{AccountUnverified: true}, nil
}

func (unverifiedWallet) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return &commodorepb.GetTenantPrimaryUserResponse{}, nil
}

// A wallet account without a mailbox or payment starts no conversation and no
// model run through the API.
func TestChatRefusesAnAccountWithoutStanding(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := NewGRPCServer(GRPCServerConfig{
		Conversations: NewConversationStore(db), Orchestrator: stubOrchestrator(), Tenants: (&tenantstatetest.Reader{}).Guard(),
		Admission: &metering.Admission{Verification: unverifiedWallet{}, Mailbox: unverifiedWallet{}, RateLimiter: metering.NewRateLimiter(30, nil)},
	})
	err = server.Chat(&skipperpb.SkipperChatRequest{Message: "hello"}, chatStream{ctx: tenantContext("tenant-a")})
	if refusal, _, _ := grpcutil.UsageRefusalState(err); refusal != grpcutil.AssistantStandingRequired {
		t.Fatalf("chat = %v, want the standing refusal", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
