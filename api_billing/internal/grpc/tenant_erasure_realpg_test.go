//go:build schema_verify

package grpc

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

func openErasurePurser(t *testing.T) *sql.DB {
	t.Helper()
	baseline, err := dbsql.Content.ReadFile("schema/purser.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, _, ok := dockerpg.OpenNativePostgresBaseline(t, "purser_erasure", baseline)
	if !ok {
		db = startPurserTransitionRealPG(t)
	}
	return db
}

func TestTenantErasureBlockers_RealPG(t *testing.T) {
	db := openErasurePurser(t)
	server := &PurserServer{db: db}
	tenantID, otherTenant, tierID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(t.Context(), query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	expect := func(tenant string, want ...string) {
		t.Helper()
		blockers, readErr := server.erasureBlockers(t.Context(), tenant)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var got []string
		for _, blocker := range blockers {
			got = append(got, blocker.GetCode()+": "+blocker.GetDetail())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("blockers:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	expect(tenantID)

	exec(`INSERT INTO purser.billing_tiers(id,tier_name,display_name) VALUES($1,'erasure-test','Erasure test')`, tierID)
	exec(`INSERT INTO purser.tenant_subscriptions(tenant_id,tier_id,status) VALUES($1,$3,'active'),($2,$3,'active')`, tenantID, otherTenant, tierID)
	exec(`INSERT INTO purser.prepaid_balances(tenant_id,balance_cents,currency) VALUES($1,250,'EUR'),($2,0,'EUR')`, tenantID, otherTenant)
	exec(`INSERT INTO purser.pending_topups(tenant_id,provider,checkout_id,amount_cents,currency,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)
		VALUES($1,'stripe','cs_erasure',500,'EUR',NOW()+INTERVAL '1 day',500,'EUR',500,1,'identity',DATE '2026-04-08')`, tenantID)
	expect(tenantID,
		"open_billing: subscriptions that are not cancelled: 1",
		"open_billing: top-ups or crypto deposits that are not finished: 1",
		"open_billing: closing the billing account has not finished",
		"prepaid_balance: prepaid balance is not zero: 250 cents EUR")
	expect(otherTenant,
		"open_billing: subscriptions that are not cancelled: 1",
		"open_billing: closing the billing account has not finished")

	// Suspended for unpaid bills is a matter of billing, not a decision about abuse.
	exec(`UPDATE purser.tenant_subscriptions SET status='suspended' WHERE tenant_id=$1`, otherTenant)
	expect(otherTenant,
		"open_billing: subscriptions that are not cancelled: 1",
		"open_billing: closing the billing account has not finished")

	exec(`UPDATE purser.tenant_subscriptions SET status='cancelled' WHERE tenant_id=$1`, tenantID)
	exec(`UPDATE purser.pending_topups SET status='expired' WHERE tenant_id=$1`, tenantID)
	exec(`UPDATE purser.prepaid_balances SET balance_cents=0 WHERE tenant_id=$1`, tenantID)
	exec(`INSERT INTO purser.tenant_billing_closures(tenant_id,closed_at,source_event_id,finalized_at) VALUES($1,NOW(),'event',NOW())`, tenantID)
	expect(tenantID, "open_billing: closing the billing account has not finished")
	exec(`UPDATE purser.tenant_billing_closures SET providers_cancelled_at=NOW() WHERE tenant_id=$1`, tenantID)
	expect(tenantID)
}
