//go:build schema_verify

package erasure

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
)

const marketRegistry = `
database: market
tables:
  market.a_orders: { rule: delete, tenant: tenant_id, columns: id tenant_id follows }
  market.b_payouts: { rule: delete, tenant: tenant_id, columns: id tenant_id order_id }
  market.c_accounts: { rule: delete, tenant: tenant_id, columns: id tenant_id }
  market.d_keys: { rule: delete, tenant: { table: market.c_accounts, match: { subject: "account:{id}" } }, columns: id subject }
  market.e_messages:
    rule: delete
    tenant: [sender_tenant_id, receiver_tenant_id]
    columns: id sender_tenant_id receiver_tenant_id
  market.f_invites:
    rule: delete
    tenant: [invited_tenant_id, inviting_tenant_id]
    shared: An invitation means nothing without either side.
    columns: id invited_tenant_id inviting_tenant_id
`

const marketSchema = `
CREATE SCHEMA market;
CREATE TABLE market.a_orders (id int PRIMARY KEY, tenant_id uuid, follows int REFERENCES market.a_orders(id));
CREATE TABLE market.b_payouts (id int PRIMARY KEY, tenant_id uuid, order_id int REFERENCES market.a_orders(id) ON DELETE CASCADE);
CREATE TABLE market.c_accounts (id int PRIMARY KEY, tenant_id uuid);
CREATE TABLE market.d_keys (id int PRIMARY KEY, subject text);
CREATE TABLE market.e_messages (id int PRIMARY KEY, sender_tenant_id uuid, receiver_tenant_id uuid);
CREATE TABLE market.f_invites (id int PRIMARY KEY, invited_tenant_id uuid, inviting_tenant_id uuid);
INSERT INTO market.a_orders VALUES (1, '%[1]s', NULL), (2, '%[1]s', 1), (3, '%[2]s', NULL);
INSERT INTO market.a_orders SELECT n, '%[1]s', NULL FROM generate_series(100, 1400) AS n;
INSERT INTO market.b_payouts VALUES (1, '%[1]s', 1), (2, '%[2]s', 3);
INSERT INTO market.c_accounts VALUES (1, '%[1]s'), (2, '%[2]s');
INSERT INTO market.d_keys VALUES (1, 'account:1'), (2, 'account:2');
INSERT INTO market.e_messages VALUES (1, '%[1]s', NULL), (2, NULL, '%[1]s'), (4, '%[2]s', NULL);
INSERT INTO market.f_invites VALUES (1, '%[1]s', '%[2]s'), (2, '%[2]s', '%[2]s');
`

func ids(t *testing.T, conn *sql.DB, table string) []int {
	t.Helper()
	var found []int
	err := eachRow(t.Context(), conn, "SELECT id FROM "+table+" ORDER BY id", func(rows *sql.Rows) error {
		var id int
		err := rows.Scan(&id)
		found = append(found, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func openMarket(t *testing.T, more string) (*sql.DB, *Database) {
	t.Helper()
	db, err := parseDatabase([]byte(marketRegistry))
	if err != nil {
		t.Fatal(err)
	}
	return openPostgres(t, "erase_market", fmt.Sprintf(marketSchema+more, tenantA, tenantB)), db
}

func eraseOnce(t *testing.T, conn *sql.DB, db *Database, tenant string) Result {
	t.Helper()
	result, err := Erase(t.Context(), conn, db, Request{ID: uuid.NewString(), TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func remaining(result Result) map[string]int64 {
	left := map[string]int64{}
	for _, count := range result.Counts {
		if count.Remaining() > 0 {
			left[count.Table] = count.Remaining()
		}
	}
	return left
}

// The keys are found through the accounts, so they must go first; the orders
// need more than one batch, and one of them follows another.
func TestEraseDeletesWhatIsFoundThroughAnotherTable_RealPG(t *testing.T) {
	conn, db := openMarket(t, "")
	eraseUntilDone(t, conn, db, tenantA)
	for table, want := range map[string][]int{
		"market.a_orders": {3}, "market.b_payouts": {2}, "market.c_accounts": {2}, "market.d_keys": {2}, "market.e_messages": {4}, "market.f_invites": {2},
	} {
		if got := ids(t, conn, table); !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", table, got, want)
		}
	}
	if again := eraseOnce(t, conn, db, tenantA); again.Deleted != 0 || !again.Done() {
		t.Errorf("a repeated call deleted %d rows, done %v", again.Deleted, again.Done())
	}
}

func TestEraseLeavesRowsThatAlsoBelongToAnotherAccount_RealPG(t *testing.T) {
	conn, db := openMarket(t, `
INSERT INTO market.e_messages VALUES (3, '%[1]s', '%[2]s');
INSERT INTO market.b_payouts VALUES (3, '%[2]s', 2);`)
	var result Result
	for range 5 {
		result = eraseOnce(t, conn, db, tenantA)
	}
	if got := ids(t, conn, "market.b_payouts"); !slices.Equal(got, []int{2, 3}) {
		t.Errorf("payouts of the other account = %v, want 2 and 3", got)
	}
	if got := ids(t, conn, "market.e_messages"); !slices.Equal(got, []int{3, 4}) {
		t.Errorf("messages = %v, want the shared 3 and the other account's 4", got)
	}
	// Order 2 stays because the other account's payout needs it, and order 1
	// because order 2 follows it.
	if want := map[string]int64{"market.a_orders": 2, "market.e_messages": 1}; result.Done() || fmt.Sprint(remaining(result)) != fmt.Sprint(want) {
		t.Errorf("remaining = %v, done %v; want %v and not done", remaining(result), result.Done(), want)
	}
}

func openPurserWithTwoAccounts(t *testing.T, date string) (*sql.DB, *Database, map[string]*seeder) {
	t.Helper()
	conn, db := openRegistered(t, "purser")
	shared := &world{rows: map[string]map[string]string{}}
	accounts := map[string]*seeder{tenantA: newSeeder(t, conn, db, tenantA, date, shared), tenantB: newSeeder(t, conn, db, tenantB, "now() + interval '20 days'", shared)}
	quietly(t, conn, func() { accounts[tenantB].seedAll(); accounts[tenantA].seedAll() })
	return conn, db, accounts
}

// What a cluster owner is owed for another account's usage points at a line of
// that account's invoice, by a key that cascades.
func TestEraseKeepsAnInvoiceLineAnotherAccountIsPaidFor_RealPG(t *testing.T) {
	conn, db, accounts := openPurserWithTwoAccounts(t, "now() - interval '1 day'")
	line := accounts[tenantA].rows["purser.invoice_line_items"]["id"]
	quietly(t, conn, func() {
		if _, err := conn.ExecContext(t.Context(), "WITH own AS (DELETE FROM purser.operator_credit_ledger WHERE cluster_owner_tenant_id = $1 RETURNING id) DELETE FROM purser.operator_credit_clawback_reversals WHERE operator_credit_ledger_id IN (SELECT id FROM own)", tenantA); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), "UPDATE purser.operator_credit_ledger SET invoice_line_item_id = "+line+", invoice_id = "+accounts[tenantA].rows["purser.billing_invoices"]["id"]+" WHERE cluster_owner_tenant_id = $1", tenantB); err != nil {
			t.Fatal(err)
		}
	})
	result := eraseOnce(t, conn, db, tenantA)
	var owed int
	if err := conn.QueryRowContext(t.Context(), "SELECT count(*) FROM purser.operator_credit_ledger WHERE cluster_owner_tenant_id = $1", tenantB).Scan(&owed); err != nil || owed != 1 {
		t.Errorf("the other account's payout rows = %d (%v), want 1", owed, err)
	}
	if want := map[string]int64{"purser.billing_invoices": 1, "purser.invoice_line_items": 1}; result.Done() || fmt.Sprint(remaining(result)) != fmt.Sprint(want) {
		t.Errorf("remaining = %v, done %v; want %v", remaining(result), result.Done(), want)
	}
}

// Rows of an append-only table go only inside an erasure of their own account.
func TestAppendOnlyRowsGoOnlyInsideTheirErasure_RealPG(t *testing.T) {
	conn, db, _ := openPurserWithTwoAccounts(t, "now() + interval '1 day'")
	remove := func(setting, tenant string) error {
		tx, err := conn.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.ExecContext(t.Context(), "SELECT set_config('frameworks.erasing_tenant', $1, true)", setting); err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(t.Context(), "DELETE FROM purser.tenant_verification_events WHERE tenant_id = $1", tenant)
		return err
	}
	if err := remove(tenantB, tenantB); err != nil {
		t.Errorf("setup: the seeded record of an erasure should admit its account: %v", err)
	}
	if _, err := conn.ExecContext(t.Context(), "DELETE FROM purser.tenant_erasures"); err != nil {
		t.Fatal(err)
	}
	if remove(tenantA, tenantA) == nil {
		t.Error("events go without a recorded erasure")
	}
	eraseUntilDone(t, conn, db, tenantA)
	if remove("", tenantB) == nil || remove(tenantA, tenantB) == nil || remove(tenantB, tenantB) == nil {
		t.Error("the erasure of one account opens the events of another")
	}
	if _, err := conn.ExecContext(t.Context(), "INSERT INTO purser.tenant_verification_events (tenant_id, outcome, actor_kind) VALUES ($1, 'verified', 'system')", tenantA); err != nil {
		t.Fatal(err)
	}
	if remove("", tenantA) == nil {
		t.Error("a session that erases nothing may delete events of an erased account")
	}
	if remove(tenantA, tenantA) != nil {
		t.Error("the erasure cannot delete an event that came later")
	}
}

// A cluster that another account is assigned to stays, and so does that account's
// assignment. An invitation goes with the invited account.
func TestEraseKeepsAClusterAnotherAccountUses_RealPG(t *testing.T) {
	conn, db := openRegistered(t, "quartermaster")
	shared := &world{rows: map[string]map[string]string{}}
	a, b := newSeeder(t, conn, db, tenantA, "now()", shared), newSeeder(t, conn, db, tenantB, "now()", shared)
	quietly(t, conn, func() {
		a.seedAll()
		b.seedAll()
		for _, statement := range []string{
			"UPDATE quartermaster.tenant_cluster_assignments SET cluster_id = " + a.rows["quartermaster.infrastructure_clusters"]["cluster_id"] + " WHERE tenant_id = '" + tenantB + "'",
			"UPDATE quartermaster.cluster_invites SET cluster_id = " + b.rows["quartermaster.infrastructure_clusters"]["cluster_id"] + " WHERE invited_tenant_id = '" + tenantA + "'",
		} {
			if _, err := conn.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
	})
	result := eraseOnce(t, conn, db, tenantA)
	if want := map[string]int64{"quartermaster.infrastructure_clusters": 1}; fmt.Sprint(remaining(result)) != fmt.Sprint(want) {
		t.Errorf("remaining = %v, want %v", remaining(result), want)
	}
	for table, column := range map[string]string{"tenant_cluster_assignments": "tenant_id", "cluster_invites": "invited_tenant_id", "infrastructure_clusters": "owner_tenant_id"} {
		var rows int
		if err := conn.QueryRowContext(t.Context(), "SELECT count(*) FROM quartermaster."+table+" WHERE "+column+" = $1", tenantB).Scan(&rows); err != nil || rows != 1 {
			t.Errorf("%s holds %d rows of the other account (%v), want 1", table, rows, err)
		}
	}
}

// The authority of a recording outlives the recording's own row; the obligation
// that announced it still names both.
func TestEraseFindsTheAuthorityOfADeletedRecording_RealPG(t *testing.T) {
	conn, db := openRegistered(t, "commodore")
	quietly(t, conn, func() {
		for tenant, recording := range map[string]string{tenantA: "aaaaaaaa-0000-4000-8000-000000000001", tenantB: "bbbbbbbb-0000-4000-8000-000000000001"} {
			for _, statement := range []string{
				"INSERT INTO commodore.media_authority_refresh_obligations (target_key, lane, target_kind, tenant_id, last_reason, last_source_service, last_source_event_id) VALUES ('media_object:artifact:%[1]s', 'event', 'artifact', '%[2]s', 'deleted', 'commodore', '1')",
				"INSERT INTO commodore.media_authority_compile_fences (scope_key, generation) VALUES ('media_object:artifact:%[1]s', 1)",
			} {
				if _, err := conn.ExecContext(t.Context(), fmt.Sprintf(statement, recording, tenant)); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	eraseUntilDone(t, conn, db, tenantA)
	for _, table := range []string{"media_authority_refresh_obligations", "media_authority_compile_fences"} {
		var rows int
		if err := conn.QueryRowContext(t.Context(), "SELECT count(*) FROM commodore."+table).Scan(&rows); err != nil || rows != 1 {
			t.Errorf("%s holds %d rows (%v), want only the other account's", table, rows, err)
		}
	}
}

// A document from before recipients were recorded shows the subscription's
// billing details. It is kept by law, so erasing them must not empty it.
func TestEraseLeavesKeptDocumentsTheirRecipient_RealPG(t *testing.T) {
	conn, db := openRegistered(t, "purser")
	documents := []string{"billing_invoices", "billing_payments", "credit_notes", "simplified_invoices"}
	shared := &world{rows: map[string]map[string]string{}}
	quietly(t, conn, func() {
		newSeeder(t, conn, db, tenantA, "now() + interval '10 days'", shared).seedAll()
		statements := []string{
			"UPDATE purser.tenant_subscriptions SET billing_name = 'Ada Recipient' WHERE tenant_id = '" + tenantA + "'",
			"UPDATE purser.billing_invoices SET status = 'paid', tax_status = 'ready', net_eur_cents = 0, vat_eur_cents = 0, gross_eur_cents = 0, document_net_minor = 0, document_vat_minor = 0, document_gross_minor = 0, tax_point_at = now(), tax_policy_version = '1', tax_decision = '{}', tax_summary = '[]'",
		}
		for _, table := range documents {
			statements = append(statements, "UPDATE purser."+table+" SET customer_snapshot = NULL")
		}
		for _, statement := range statements {
			if _, err := conn.ExecContext(t.Context(), statement); err != nil {
				t.Fatalf("%v\n%s", err, statement)
			}
		}
	})
	if _, err := conn.ExecContext(t.Context(), "UPDATE purser.billing_invoices SET customer_snapshot = '{}'"); err == nil {
		t.Fatal("an issued invoice took a recipient outside an erasure")
	}
	eraseUntilDone(t, conn, db, tenantA)
	for _, table := range documents {
		var name sql.NullString
		if err := conn.QueryRowContext(t.Context(), "SELECT customer_snapshot->>'name' FROM purser."+table+" WHERE tenant_id = $1", tenantA).Scan(&name); err != nil || name.String != "Ada Recipient" {
			t.Errorf("%s names the recipient %q (%v)", table, name.String, err)
		}
	}
	var left int
	if err := conn.QueryRowContext(t.Context(), "SELECT count(*) FROM purser.tenant_subscriptions WHERE billing_name = 'Ada Recipient'").Scan(&left); err != nil || left != 0 {
		t.Errorf("the subscription still names the customer (%v)", err)
	}
}
