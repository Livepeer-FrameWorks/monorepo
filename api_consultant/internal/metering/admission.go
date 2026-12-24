package metering

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MaxMessageRunes bounds one chat message or question.
const MaxMessageRunes = 10000

const standingTimeout = 5 * time.Second

// VerificationClient answers whether a tenant is verified by a payment.
type VerificationClient interface {
	GetTenantAdmissionStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error)
}

// MailboxClient answers whether a tenant has a verified mailbox.
type MailboxClient interface {
	GetTenantPrimaryUser(ctx context.Context, tenantID string) (*commodorepb.GetTenantPrimaryUserResponse, error)
}

// Admission decides whether a tenant may start a model run. Every entry point
// that starts one for a tenant shares one Admission, so its hourly budget
// counts them together. A wallet account costs nothing to create while a model
// run costs the platform money, so a tenant needs a verified mailbox or a
// verified account first.
type Admission struct {
	Verification VerificationClient
	Mailbox      MailboxClient
	RateLimiter  *RateLimiter
	Logger       logging.Logger
}

// Admit spends one run of the tenant's budget or returns the refusal.
func (a *Admission) Admit(tenantID, message string) error {
	if utf8.RuneCountInString(message) > MaxMessageRunes {
		return grpcutil.UsageRefusalError(grpcutil.MessageTooLong, 0)
	}
	if a == nil {
		return status.Error(codes.Unavailable, "account verification is temporarily unavailable; try again")
	}
	if err := a.requireStanding(tenantID); err != nil {
		return err
	}
	allowed, _, resetSeconds := a.RateLimiter.Allow(tenantID)
	if allowed {
		return nil
	}
	return grpcutil.UsageRefusalError(grpcutil.AssistantRateLimited, time.Duration(max(resetSeconds, 1))*time.Second)
}

// requireStanding reads with the service's own identity: Commodore answers the
// mailbox question to services only.
func (a *Admission) requireStanding(tenantID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), standingTimeout)
	defer cancel()
	known := a.Verification != nil && a.Mailbox != nil
	if a.Verification != nil {
		billing, err := a.Verification.GetTenantAdmissionStatus(ctx, tenantID)
		switch {
		case err != nil:
			a.warn(err, tenantID, "Could not read the verification of a tenant that wants a model run")
			known = false
		case !billing.GetAccountUnverified():
			return nil
		}
	}
	if a.Mailbox != nil {
		user, err := a.Mailbox.GetTenantPrimaryUser(ctx, tenantID)
		switch {
		case err == nil && user.GetVerifiedMailbox():
			return nil
		case err != nil && status.Code(err) != codes.NotFound:
			a.warn(err, tenantID, "Could not read the mailbox of a tenant that wants a model run")
			known = false
		}
	}
	if !known {
		return status.Error(codes.Unavailable, "account verification is temporarily unavailable; try again")
	}
	return grpcutil.UsageRefusalError(grpcutil.AssistantStandingRequired, 0)
}

func (a *Admission) warn(err error, tenantID, message string) {
	if a.Logger != nil {
		a.Logger.WithError(err).WithField("tenant_id", tenantID).Warn(message)
	}
}
