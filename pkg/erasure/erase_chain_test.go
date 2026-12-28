//go:build schema_verify

package erasure

import (
	"fmt"
	"testing"
)

const rowsRegistry = `
database: shop
tables:
  shop.accounts: { rule: delete, tenant: tenant_id, columns: id tenant_id }
  shop.boxes:
    rule: delete
    tenant: { table: shop.accounts, match: { account_id: id } }
    columns: id account_id
  shop.labels:
    rule: delete
    tenant: { table: shop.boxes, match: { box_id: id } }
    columns: box_id
  shop.audit: { rule: keep, tenant: tenant_id, keep: { until: ends_at, basis: Shown to an auditor. }, columns: tenant_id ends_at }
`

const rowsSchema = `
CREATE SCHEMA shop;
CREATE TABLE shop.accounts (id int PRIMARY KEY, tenant_id uuid);
CREATE TABLE shop.boxes (id int PRIMARY KEY, account_id int REFERENCES shop.accounts);
CREATE TABLE shop.labels (box_id int NOT NULL REFERENCES shop.boxes);
CREATE TABLE shop.audit (tenant_id uuid NOT NULL, ends_at timestamptz NOT NULL);
INSERT INTO shop.accounts VALUES (1, '%[1]s'), (2, '%[2]s');
INSERT INTO shop.boxes VALUES (10, 1), (20, 2);
INSERT INTO shop.labels VALUES (10), (10), (20);
INSERT INTO shop.audit VALUES ('%[1]s', now() + interval '1 day');
`

// Rows that are found through other rows go before those, also in a table
// without a primary key, and rows with another rule or of another account stay.
func TestEraseFollowsAChainOfTables_RealPG(t *testing.T) {
	db, err := parseDatabase([]byte(rowsRegistry))
	if err != nil {
		t.Fatal(err)
	}
	conn := openPostgres(t, "erase_rows", fmt.Sprintf(rowsSchema, tenantA, tenantB))
	for _, want := range []int64{4, 0} {
		result, err := Erase(t.Context(), conn, db, Request{TenantID: tenantA})
		if err != nil || result.Deleted != want || !result.Done() {
			t.Fatalf("result = %+v (%v), want %d deleted rows and nothing left", result, err, want)
		}
	}
	var accounts, boxes, labels, audit int
	if err := conn.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM shop.accounts), (SELECT count(*) FROM shop.boxes),
		(SELECT count(*) FROM shop.labels), (SELECT count(*) FROM shop.audit)`).Scan(&accounts, &boxes, &labels, &audit); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || boxes != 1 || labels != 1 || audit != 1 {
		t.Errorf("left %d accounts, %d boxes, %d labels and %d audit rows, want one of each", accounts, boxes, labels, audit)
	}
}
