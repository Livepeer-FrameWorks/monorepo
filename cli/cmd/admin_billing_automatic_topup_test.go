package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type automaticTopupInspectClient struct {
	fakeAdminBillingClient
	settings *purserpb.AutomaticTopupSettings
}

func (f *automaticTopupInspectClient) GetAutomaticTopup(context.Context, *purserpb.GetAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error) {
	return f.settings, nil
}

func TestAutomaticTopupInspectShowsWhyTopupsAreUnavailable(t *testing.T) {
	client := &automaticTopupInspectClient{settings: &purserpb.AutomaticTopupSettings{
		Available:         false,
		UnavailableReason: "This account has no billing subscription. Automatic top-ups require prepaid PAYG.",
	}}
	var out bytes.Buffer
	target := billingTenantTarget{TenantID: "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"}
	if err := runAutomaticTopupCommand(context.Background(), &out, client, nil, "", target, false, "", false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Available: false", "Unavailable because: This account has no billing subscription."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("inspect output lacks %q:\n%s", want, out.String())
		}
	}
}
