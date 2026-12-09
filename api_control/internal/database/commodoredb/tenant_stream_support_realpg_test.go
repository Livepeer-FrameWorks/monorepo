//go:build schema_verify

package commodoredb

import (
	"context"
	"testing"
)

// The support read pages one tenant's live streams in id order: another tenant's stream and a deleted stream
// never appear, and a page after an id starts strictly after it.
func TestTenantStreamSupportPageStaysOnOneTenant_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx := context.Background()
	q := New(db)
	const tenant = "11000000-0000-0000-0000-0000000000a1"
	const other = "11000000-0000-0000-0000-0000000000a2"
	const user = "22000000-0000-0000-0000-0000000000a1"
	const otherUser = "22000000-0000-0000-0000-0000000000a2"
	if _, err := db.Exec(`INSERT INTO commodore.users(id,tenant_id,email,password_hash) VALUES($1,$2,'support-a@example.test','x'),($3,$4,'support-b@example.test','x')`,
		user, tenant, otherUser, other); err != nil {
		t.Fatal(err)
	}
	streams := []struct{ id, tenant, user, name, deleted string }{
		{"33000000-0000-0000-0000-0000000000a1", tenant, user, "support-a1", ""},
		{"33000000-0000-0000-0000-0000000000a2", tenant, user, "support-a2", ""},
		{"33000000-0000-0000-0000-0000000000a3", tenant, user, "support-a3", "deleted"},
		{"33000000-0000-0000-0000-0000000000a4", other, otherUser, "support-b1", ""},
	}
	for _, s := range streams {
		if _, err := db.Exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,stream_key,playback_id,internal_name,title,deleted_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,CASE WHEN $8::text = '' THEN NULL ELSE NOW() END)`,
			s.id, s.tenant, s.user, s.name+"-key", s.name+"-play", s.name, s.name, s.deleted); err != nil {
			t.Fatal(err)
		}
	}

	page, err := q.ListTenantStreamSupportPage(ctx, ListTenantStreamSupportPageParams{TenantID: tenant, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, row := range page {
		names = append(names, row.InternalName)
	}
	if len(names) != 2 || names[0] != "support-a1" || names[1] != "support-a2" {
		t.Fatalf("first page = %v, want the tenant's two live streams in id order", names)
	}

	next, err := q.ListTenantStreamSupportPage(ctx, ListTenantStreamSupportPageParams{TenantID: tenant, AfterID: page[0].ID, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].InternalName != "support-a2" {
		t.Fatalf("page after %s = %+v, want only support-a2", page[0].ID, next)
	}
}
