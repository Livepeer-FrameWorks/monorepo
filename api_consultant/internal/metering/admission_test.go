package metering

import (
	"context"
	"errors"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeStanding struct {
	unverified, mailbox    bool
	billingErr, mailboxErr error
}

func (f fakeStanding) GetTenantAdmissionStatus(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return &purserpb.GetTenantAdmissionStatusResponse{AccountUnverified: f.unverified}, f.billingErr
}

func (f fakeStanding) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return &commodorepb.GetTenantPrimaryUserResponse{VerifiedMailbox: f.mailbox}, f.mailboxErr
}

func TestAdmissionRequiresStanding(t *testing.T) {
	unreachable := errors.New("unreachable")
	for name, tc := range map[string]struct {
		standing fakeStanding
		want     codes.Code
	}{
		"wallet account without mailbox or payment": {fakeStanding{unverified: true}, codes.FailedPrecondition},
		"no primary user":                      {fakeStanding{unverified: true, mailboxErr: status.Error(codes.NotFound, "none")}, codes.FailedPrecondition},
		"verified mailbox":                     {fakeStanding{unverified: true, mailbox: true}, codes.OK},
		"verified by payment":                  {fakeStanding{}, codes.OK},
		"billing unreadable, verified mailbox": {fakeStanding{billingErr: unreachable, mailbox: true}, codes.OK},
		"billing unreadable, no mailbox":       {fakeStanding{billingErr: unreachable}, codes.Unavailable},
		"mailbox unreadable":                   {fakeStanding{unverified: true, mailboxErr: unreachable}, codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			a := &Admission{Verification: tc.standing, Mailbox: tc.standing, RateLimiter: NewRateLimiter(5, nil)}
			if got := status.Code(a.Admit("tenant-a", "hello")); got != tc.want {
				t.Fatalf("Admit = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAdmissionBoundsRunsAndMessages(t *testing.T) {
	standing := fakeStanding{mailbox: true}
	a := &Admission{Verification: standing, Mailbox: standing, RateLimiter: NewRateLimiter(2, nil)}
	if got := status.Code(a.Admit("tenant-a", strings.Repeat("é", MaxMessageRunes+1))); got != codes.InvalidArgument {
		t.Fatalf("too long message = %s", got)
	}
	for i, want := range []codes.Code{codes.OK, codes.OK, codes.ResourceExhausted} {
		if got := status.Code(a.Admit("tenant-a", "hello")); got != want {
			t.Fatalf("run %d = %s, want %s", i+1, got, want)
		}
	}
	if err := a.Admit("tenant-b", "hello"); err != nil {
		t.Fatalf("another tenant = %v", err)
	}
	if got := status.Code((*Admission)(nil).Admit("tenant-a", "hello")); got != codes.Unavailable {
		t.Fatalf("missing admission = %s, want a refusal", got)
	}
}
