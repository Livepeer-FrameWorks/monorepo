//go:build schema_verify

package purserdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestProviderWebhookPreRenewalClaimsHonoured_RealPG(t *testing.T) {
	verifyProviderWebhookPreRenewalClaims(t, startQueryCatalogRealPG(t))
}

func TestProviderWebhookPreRenewalClaimsHonoured_RealYugabyte(t *testing.T) {
	verifyProviderWebhookPreRenewalClaims(t, startQueryCatalogRealYugabyte(t))
}

// During a rolling upgrade a Purser replica that does not renew claims holds
// a webhook for its two-minute lease from claimed_at. A replica with renewed
// one-minute leases leaves it until that lease ran out, takes a renewed claim
// back once its stored lease end passed, and treats a stale lease end from an
// earlier renewed claim as no lease end.
func verifyProviderWebhookPreRenewalClaims(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	q := New(db)
	if err := q.EnqueueProviderWebhook(ctx, EnqueueProviderWebhookParams{
		Provider: "stripe", EventKey: "evt_pre_renewal", Headers: json.RawMessage(`{}`), RawPayload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	const preRenewal = 2 * time.Minute
	claimable := func(want int) []ClaimProviderWebhooksRow {
		t.Helper()
		rows, err := q.ClaimProviderWebhooks(ctx, ClaimProviderWebhooksParams{
			PreRenewalLeaseMilliseconds: preRenewal.Milliseconds(), BatchSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != want {
			t.Fatalf("claimable webhooks = %d, want %d", len(rows), want)
		}
		return rows
	}
	set := func(assignments string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE purser.provider_webhook_inbox SET `+assignments+` WHERE event_key = 'evt_pre_renewal'`); err != nil {
			t.Fatal(err)
		}
	}

	set(`status = 'processing', claimed_at = NOW() - INTERVAL '90 seconds', lease_token = gen_random_uuid()`)
	claimable(0)
	set(`claimed_at = NOW() - INTERVAL '3 minutes'`)
	id := claimable(1)[0].ID

	if err := q.MarkProviderWebhookProcessing(ctx, MarkProviderWebhookProcessingParams{
		LeaseMilliseconds: time.Minute.Milliseconds(), LeaseToken: uuid.NewString(), ID: id,
	}); err != nil {
		t.Fatal(err)
	}
	claimable(0)
	set(`leased_until = NOW() - INTERVAL '1 second', claimed_at = NOW() - INTERVAL '61 seconds'`)
	claimable(1)

	set(`claimed_at = NOW() - INTERVAL '90 seconds', leased_until = NOW() - INTERVAL '100 seconds'`)
	claimable(0)
}
