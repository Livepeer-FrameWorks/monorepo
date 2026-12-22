package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/delivery"
	"frameworks/api_webhooks/internal/ledger"
	"frameworks/api_webhooks/internal/validate"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/webhooksig"
)

// A Bosun replica that vanishes mid-batch holds its claimed notifications only
// until its lease runs out, so the lease must be about a minute; a live
// replica sending a slow batch keeps its claims because the store renews them.
func TestNotificationOutboxLeaseReleasesASilentWorkersRowsWithinAMinute(t *testing.T) {
	if notificationOutboxConfig.Lease > time.Minute {
		t.Fatalf("notification outbox lease = %s, want at most a minute", notificationOutboxConfig.Lease)
	}
	if _, ok := any(&ledger.NotificationStore{}).(outbox.LeaseRenewer); !ok {
		t.Fatal("the notification outbox store does not renew leases; a short lease would hand a live worker's batch to another replica")
	}
}

// The one policy that saving and delivering share refuses a blocklisted host
// from the in-memory list, before it is resolved or dialed.
func TestWebhookPolicyRefusesBlocklistedHosts(t *testing.T) {
	blocked := blocklistcache.New(func() blocklistcache.Source { return nil }, logging.NewLogger(), blocklist.TargetHost)
	policy := webhookDestinationPolicy(false, blocked)
	const endpoint = "https://hooks.blocked.invalid/in"
	key, err := webhooksig.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	send := func() ledger.Outcome {
		sender := &delivery.Sender{HTTP: delivery.NewHTTPClient(delivery.ClientOptions{Policy: policy})}
		return sender.Send(t.Context(), endpoint, "msg_1", []byte("{}"), []webhooksig.Key{key})
	}
	if got := send(); got.ErrorClass == delivery.ClassBlockedDestination {
		t.Fatalf("a host that is not listed was refused: %+v", got)
	}
	blocked.Store(blocklist.NewSnapshot([]blocklist.Entry{{ID: "entry-1", Type: blocklist.TargetHost, Value: "blocked.invalid"}}))
	if got := send(); got.ErrorClass != delivery.ClassBlockedDestination || !got.Permanent {
		t.Errorf("delivery to a blocklisted host = %+v, want a permanent refusal", got)
	}
	if _, err := validate.URL(t.Context(), policy, endpoint); !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "not allowed on this platform") {
		t.Errorf("saving a blocklisted host = %v, want a refusal", err)
	}
}
