package grpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
)

// Refused sign-ups are counted per coarse network and sent as one batch, so a
// wave costs no write per attempt.
func TestRefusedSignupsAreReportedAsOneBatch(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	for _, address := range []string{"192.0.2.9", "192.0.2.77", "192.0.2.9"} {
		expectEmailNotBlocked(mock)
		expectSignupsPaused(mock, "email", true)
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-client-ip", address))
		if _, err := s.Register(ctx, registerRequest("new@example.com")); err != nil {
			t.Fatal(err)
		}
	}
	var sent []*ipcpb.ServiceEvent
	if err := s.signupRefusals.flush(func(event *ipcpb.ServiceEvent) error { sent = append(sent, event); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].GetEventType() != serviceevents.APIAuthFailureBatch || sent[0].GetTenantId() != "" {
		t.Fatalf("sent %v, want one platform batch", sent)
	}
	aggregates := sent[0].GetApiAuthFailureBatch().GetAggregates()
	if len(aggregates) != 1 || aggregates[0].GetCount() != 3 || aggregates[0].GetIpPrefix() != "192.0.2.0/24" ||
		aggregates[0].GetSurface() != "signup/email" || aggregates[0].GetReason() != "signup_paused" {
		t.Fatalf("aggregates = %v", aggregates)
	}
	if raw, _ := protojson.Marshal(sent[0]); strings.Contains(string(raw), "new@") || strings.Contains(string(raw), "192.0.2.77") {
		t.Fatalf("batch names an address or a mailbox: %s", raw)
	}
}

func TestSignupRefusalsAreBoundedAndKeptAfterAFailure(t *testing.T) {
	var refusals signupRefusals
	now := time.Now()
	for i := range maxSignupRefusalKeys + 50 {
		refusals.add(signupMethodWallet, "signup_blocked", fmt.Sprintf("10.%d.%d.1", i/256, i%256), now)
	}
	total := func(event *ipcpb.ServiceEvent) (keys int, count uint32) {
		for _, aggregate := range event.GetApiAuthFailureBatch().GetAggregates() {
			keys, count = keys+1, count+aggregate.GetCount()
		}
		return keys, count
	}
	if err := refusals.flush(func(*ipcpb.ServiceEvent) error { return errors.New("offline") }); err == nil {
		t.Fatal("a failed send was reported as sent")
	}
	var sent *ipcpb.ServiceEvent
	if err := refusals.flush(func(event *ipcpb.ServiceEvent) error { sent = event; return nil }); err != nil {
		t.Fatal(err)
	}
	if keys, count := total(sent); keys > maxSignupRefusalKeys+1 || count != maxSignupRefusalKeys+50 {
		t.Fatalf("keys=%d count=%d; want at most %d networks and every refusal", keys, count, maxSignupRefusalKeys+1)
	}
	if err := refusals.flush(func(*ipcpb.ServiceEvent) error { t.Fatal("sent an empty batch"); return nil }); err != nil {
		t.Fatal(err)
	}
}
