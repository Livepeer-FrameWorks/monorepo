package main

import (
	"frameworks/api_incidents/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

// notificationErasers names the channels that operators are notified in. Lookout
// cannot search or delete the messages there.
func notificationErasers(current func() *appconfig.Lookout) map[string]erasureserver.OutsideEraser {
	return map[string]erasureserver.OutsideEraser{
		"operator notifications": erasureserver.ConfirmedByOperator("messages in", func() []string {
			cfg := current()
			var used []string
			if len(cfg.NotifyEmailTo) > 0 {
				used = append(used, "mail to operators")
			}
			for channel, configured := range map[string]bool{
				"Slack":   cfg.SlackWebhookURL+cfg.OpsSlackWebhookURL+cfg.BusinessPulseSlackWebhookURL != "",
				"Discord": cfg.DiscordWebhookURL+cfg.OpsDiscordWebhookURL+cfg.BusinessPulseDiscordWebhookURL != "",
			} {
				if configured {
					used = append(used, channel)
				}
			}
			return used
		}),
	}
}
