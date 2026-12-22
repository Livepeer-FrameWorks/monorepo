package grpc

import (
	"context"
	"net"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
)

func burnerMailServer(context.Context, string) ([]*net.MX, error) {
	return []*net.MX{{Host: "mail.wallywatts.com."}}, nil
}

// A domain minted today is on no list; its mail server gives it away.
func TestLinkEmailRefusesAnUnlistedDomainOnABurnerMailServer(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.lookupMX = burnerMailServer
	_, err := s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: "probe@minted-today.example", Password: "new-password"})
	wantCode(t, err, codes.InvalidArgument)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterRefusesAnUnlistedDomainOnABurnerMailServer(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.lookupMX = burnerMailServer
	resp, err := s.Register(context.Background(), registerRequest("probe@minted-today.example"))
	if err != nil || resp.GetSuccess() || resp.GetMessage() != "disposable email addresses are not accepted" {
		t.Fatalf("Register = %v, %v; want the disposable refusal", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
