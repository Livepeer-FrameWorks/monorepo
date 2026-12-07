//go:build schema_verify

package handlers

import (
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

func TestGetAutomaticTopupForTenantWithoutSubscriptionReportsUnavailableState_RealPG(t *testing.T) {
	db := startProviderReservationDatabase(t)
	tenant := uuid.NewString()
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM purser.tenant_subscriptions WHERE tenant_id=$1`, tenant).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("fixture tenant already has %d subscriptions (err %v)", rows, err)
	}
	svc := &Service{db: db, logger: logging.NewLogger()}

	state, err := svc.GetAutomaticTopup(t.Context(), tenant)
	if err != nil {
		t.Fatalf("reading top-up settings for a tenant without a billing subscription failed: %v", err)
	}
	if state.Available || state.Enabled {
		t.Fatalf("available=%t enabled=%t for a tenant without a billing subscription", state.Available, state.Enabled)
	}
	if !strings.Contains(state.UnavailableReason, "no billing subscription") {
		t.Fatalf("unavailable reason %q does not name the missing billing subscription", state.UnavailableReason)
	}

	_, err = svc.SetAutomaticTopup(t.Context(), tenant, AutomaticTopupPolicy{Enabled: false, Actor: "account-owner"})
	if err != nil {
		t.Fatalf("disabling for a tenant without a billing subscription failed: %v", err)
	}
}
