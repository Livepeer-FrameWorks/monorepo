package main

import (
	"testing"
	"time"

	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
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
