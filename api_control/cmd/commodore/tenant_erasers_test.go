package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"frameworks/api_control/internal/appconfig"

	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestOutsideErasersOfAnInstallationWithoutTheSystems(t *testing.T) {
	erasers := newTenantOutsideErasers(&appconfig.Commodore{}, nil, nil, logging.NewLogger())
	for _, system := range []string{"chatwoot", "listmonk", "email provider"} {
		got, err := erasers[system](t.Context(), "request", "tenant", []string{"a@example.com"})
		if err != nil || !got.GetDone() || !got.GetNotApplicable() {
			t.Errorf("%s = %v, %v; want not applicable", system, got, err)
		}
	}
	// Only Purser and Navigator know whether theirs are in use.
	for _, system := range []string{"stripe", "mollie", "dns providers", "certificate authorities"} {
		if erasers[system] != nil {
			t.Errorf("%s has an eraser without its service", system)
		}
	}
	clients := map[string]*erasureclient.GRPCClient{"purser": {}, "navigator": {}, deckhand: {}}
	erasers = newTenantOutsideErasers(&appconfig.Commodore{DeckhandGRPCAddr: "deckhand:19006"}, clients, nil, logging.NewLogger())
	for _, system := range []string{"stripe", "mollie", "dns providers", "certificate authorities", "chatwoot"} {
		if erasers[system] == nil {
			t.Errorf("%s has no eraser", system)
		}
	}
}

func TestOutsideSystemsThatAreHalfConfiguredAreNotTakenForErased(t *testing.T) {
	erasers := newTenantOutsideErasers(&appconfig.Commodore{DeckhandGRPCAddr: "deckhand:19006", ListmonkURL: "http://listmonk", SMTPHost: "smtp.example.com"}, nil, nil, logging.NewLogger())
	for _, system := range []string{"listmonk", "email provider"} {
		got, err := erasers[system](t.Context(), "request", "tenant", nil)
		if err != nil || got.GetNotApplicable() || len(got.GetUnconfirmed()) != 1 {
			t.Errorf("%s = %v, %v; want it named as unconfirmed", system, got, err)
		}
	}
	if erasers["chatwoot"] != nil {
		t.Error("an unreachable Deckhand counts as not in use")
	}
}

type fakeSubscribers map[string]error

func (f fakeSubscribers) DeleteSubscriber(_ context.Context, address string) (bool, error) {
	err, known := f[address]
	return known && err == nil, err
}

func TestNewsletterEraserStopsAtAFailureWithoutTheAddress(t *testing.T) {
	erase := eraseSubscribers(fakeSubscribers{"a@example.com": nil, "b@example.com": errors.New("status 429 for b@example.com")})
	if got, err := erase(t.Context(), erasureserver.OutsideRequest{Emails: []string{"a@example.com", "c@example.com"}}); err != nil || got.Deleted != 1 {
		t.Fatalf("result = %+v, %v", got, err)
	}
	if _, err := erase(t.Context(), erasureserver.OutsideRequest{Emails: []string{"b@example.com"}}); err == nil || strings.Contains(err.Error(), "b@example.com") {
		t.Fatalf("err = %v, want a failure without the address", err)
	}
}
