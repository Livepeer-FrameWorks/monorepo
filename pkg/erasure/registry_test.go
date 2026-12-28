package erasure

import (
	"strings"
	"testing"
	"time"
)

const validRegistry = `
database: shop
dates:
  documents: [shop.invoices.retention_until]
tables:
  shop.customers: { rule: anonymise, tenant: tenant_id, columns: { anonymise: email, not_personal: id tenant_id } }
  shop.invoices:
    rule: keep
    tenant: tenant_id
    keep: { until: retention_until, basis: The document has a date. }
    columns: { keep: id tenant_id retention_until, anonymise: note }
  shop.lines:
    rule: keep
    tenant: { table: shop.invoices, match: { invoice_id: id } }
    keep: { until: documents, basis: Explains the invoice. }
    columns: id invoice_id
  shop.notes:
    rule: delete
    tenant:
      - tenant_id
      - { table: shop.customers, match: { subject: "customer:{id}" }, where: { kind: customer } }
      - { prefix: { object_key: ["notes/{tenant}/"] } }
    counterparty: [seller_tenant_id]
    columns: tenant_id subject kind object_key seller_tenant_id
  shop.attempts:
    rule: expires
    untraceable: No account exists yet.
    expires: { from: at, after: 90d }
    columns: at network
  shop.jobs: { rule: not_personal, columns: name }
`

func TestParseDatabaseAcceptsEveryRule(t *testing.T) {
	db, err := parseDatabase([]byte(validRegistry))
	if err != nil {
		t.Fatal(err)
	}
	if got := db.Tables["shop.lines"].Columns.Rules["invoice_id"]; got != RuleKeep {
		t.Fatalf("plain columns have rule %q, want the table's", got)
	}
	if got := db.Tables["shop.invoices"].Columns.Rules["note"]; got != RuleAnonymise {
		t.Fatalf("note has rule %q", got)
	}
	if got := time.Duration(db.Tables["shop.attempts"].Expires.After); got != 90*24*time.Hour {
		t.Fatalf("after = %v", got)
	}
}

func TestParseDatabaseRefusesIncompleteRules(t *testing.T) {
	for name, tc := range map[string]struct{ old, new, want string }{
		"unknown rule":           {"rule: not_personal", "rule: shred", `unknown rule "shred"`},
		"unknown field":          {"rule: not_personal", "rule: not_personal, note: x", "not found"},
		"no tenant":              {"    tenant: tenant_id\n    keep", "    keep", "shop.invoices: cannot be traced to a tenant"},
		"keep without basis":     {"basis: Explains the invoice.", `basis: ""`, "needs a date (until) and a basis"},
		"keep without date":      {"until: documents, ", "", "needs a date (until) and a basis"},
		"keep until nothing":     {"until: documents", "until: someday", "neither a column nor a named date"},
		"keep without entry":     {"    keep: { until: documents, basis: Explains the invoice. }\n", "", "belong together"},
		"expiry without column":  {"from: at", "from: seen", "not a column"},
		"expiry without entry":   {"    expires: { from: at, after: 90d }\n", "", "belong together"},
		"untraceable delete":     {"rule: expires", "rule: delete", "only an expiring table"},
		"unregistered parent":    {"table: shop.invoices, match", "table: shop.orders, match", "joins shop.orders, which is not registered"},
		"unregistered column":    {"match: { invoice_id: id }", "match: { invoice_id: number }", "shop.invoices.number"},
		"untraced parent":        {"table: shop.invoices, match: { invoice_id: id }", "table: shop.jobs, match: { invoice_id: name }", "joins shop.jobs, which cannot be traced"},
		"loop":                   {"table: shop.invoices, match: { invoice_id: id }", "table: shop.lines, match: { invoice_id: id }", "loops"},
		"prefix without tenant":  {"notes/{tenant}/", "notes/", "does not contain the tenant"},
		"unbounded preparation":  {"tables:\n", "before: [UPDATE shop.invoices SET note = '']\ntables:\n", "does not change a registered table by its tenant column"},
		"preparation elsewhere":  {"tables:\n", "before: [DELETE FROM shop.orders WHERE tenant_id = $1]\ntables:\n", "does not change a registered table by its tenant column"},
		"undeclared other party": {"    counterparty: [seller_tenant_id]\n", "", "seller_tenant_id is neither a tenant path nor a counterparty"},
		"two rules for a column": {"anonymise: note", "anonymise: note id", "column id has two rules"},
		"kept column in delete":  {"columns: tenant_id subject kind object_key seller_tenant_id", "columns: { keep: tenant_id subject kind object_key seller_tenant_id }", `cannot be "keep" in a table with rule delete`},
		"anonymise clears none":  {"{ anonymise: email, not_personal: id tenant_id }", "{ not_personal: email id tenant_id }", "clears no column"},
		"untraced date":          {"documents: [shop.invoices.retention_until]", "documents: [shop.jobs.name]", "not a column of a table that is traced"},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Count(validRegistry, tc.old) != 1 {
				t.Fatalf("%q does not occur once", tc.old)
			}
			_, err := parseDatabase([]byte(strings.Replace(validRegistry, tc.old, tc.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseStoresRefusesIncompleteRules(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"no rule":          {"redis: { a: }", "redis a: has no rule"},
		"no duration":      {"kafka: { a: { rule: expires, holds: x } }", "needs a duration"},
		"stray duration":   {"kafka: { a: { rule: delete, after: 1d, holds: x } }", "only rule expires has a duration"},
		"impossible rule":  {"redis: { a: { rule: keep, holds: x } }", "not possible"},
		"nothing held":     {"redis: { a: { rule: delete } }", "does not say what it holds"},
		"outside, no code": {"outside: { a: { rule: delete, holds: x } }", "names no code"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseStores([]byte(tc.content))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDeletedRowsFollowTheRule(t *testing.T) {
	for rule, want := range map[Rule]int64{RuleDelete: 3, RuleKeep: 3, RuleAnonymise: 0, RuleExpires: 0} {
		if got := (TableCount{Rule: rule, Rows: 5, Held: 2}).Deleted(); got != want {
			t.Errorf("%s deletes %d of 5 rows with 2 held, want %d", rule, got, want)
		}
	}
}

func TestCountRefusesATenantThatIsNotAUUID(t *testing.T) {
	db, err := parseDatabase([]byte(validRegistry))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Count(t.Context(), nil, db, "' OR true"); err == nil {
		t.Fatal("Count accepted a tenant ID that is not a UUID")
	}
}
