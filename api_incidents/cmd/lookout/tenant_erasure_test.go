package main

import (
	"testing"

	"frameworks/api_incidents/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

func TestNotificationsNeedAnOperatorOnlyWithAChannel(t *testing.T) {
	cfg := &appconfig.Lookout{}
	erase := notificationErasers(func() *appconfig.Lookout { return cfg })["operator notifications"]
	if got, err := erase(t.Context(), erasureserver.OutsideRequest{}); err != nil || !got.NotApplicable {
		t.Fatalf("without a channel = %+v, %v; want not applicable", got, err)
	}
	cfg = &appconfig.Lookout{NotifyEmailTo: []string{"ops@example.com"}, OpsDiscordWebhookURL: "https://discord.example/hook"}
	got, err := erase(t.Context(), erasureserver.OutsideRequest{})
	if err != nil || !got.NeedsConfirmation || len(got.Unconfirmed) != 1 || got.Unconfirmed[0] != "messages in: Discord, mail to operators" {
		t.Fatalf("with two channels = %+v, %v", got, err)
	}
}
