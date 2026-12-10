//go:build schema_verify

package commodoredb

import (
	"context"
	"testing"
	"time"
)

// The inventory reads return one tenant's sources, push targets and artifact
// totals: another tenant's rows and a deleted stream's source never appear.
func TestTenantInventoryStaysOnOneTenant_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx := context.Background()
	q := New(db)
	const tenant = "11000000-0000-0000-0000-0000000000b1"
	const other = "11000000-0000-0000-0000-0000000000b2"
	const user = "22000000-0000-0000-0000-0000000000b1"
	const otherUser = "22000000-0000-0000-0000-0000000000b2"
	if _, err := db.Exec(`INSERT INTO commodore.users(id,tenant_id,email,password_hash) VALUES($1,$2,'inventory-a@example.test','x'),($3,$4,'inventory-b@example.test','x')`,
		user, tenant, otherUser, other); err != nil {
		t.Fatal(err)
	}
	streams := []struct{ id, tenant, user, name, mode, deleted string }{
		{"33000000-0000-0000-0000-0000000000b1", tenant, user, "inventory-a1", "pull", ""},
		{"33000000-0000-0000-0000-0000000000b2", tenant, user, "inventory-a2", "pull", "deleted"},
		{"33000000-0000-0000-0000-0000000000b3", tenant, user, "inventory-a3", "mist_native", ""},
		{"33000000-0000-0000-0000-0000000000b4", other, otherUser, "inventory-b1", "pull", ""},
	}
	for _, s := range streams {
		if _, err := db.Exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,stream_key,playback_id,internal_name,title,ingest_mode,deleted_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,CASE WHEN $9::text = '' THEN NULL ELSE NOW() END)`,
			s.id, s.tenant, s.user, s.name+"-key", s.name+"-play", s.name, s.name, s.mode, s.deleted); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{streams[0].id, streams[1].id, streams[3].id} {
		if _, err := db.Exec(`INSERT INTO commodore.stream_pull_sources(stream_id,source_uri_enc) VALUES($1,'enc-'||$1::text)`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO commodore.stream_mist_sources(stream_id,source_spec,source_kind,allowed_cluster_ids) VALUES($1,'ts-exec:true','exec',ARRAY['media-a'])`, streams[2].id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commodore.push_targets(tenant_id,stream_id,platform,name,target_uri) VALUES($1,$2,'twitch','mine','enc-a'),($3,$4,'custom','theirs','enc-b')`,
		tenant, streams[0].id, other, streams[3].id); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO commodore.clips(tenant_id,user_id,stream_id,clip_hash,internal_name,playback_id,title,start_time,duration,size_bytes,created_at)
		VALUES($1,$2,$3,'cliphash-b1','clip-b1','clip-play-b1','c',0,1000,500,$4),($1,$2,$3,'cliphash-b2','clip-b2','clip-play-b2','c',0,1000,NULL,NOW()),
		      ($5,$6,$7,'cliphash-b3','clip-b3','clip-play-b3','c',0,1000,900,NOW())`,
		tenant, user, streams[0].id, old, other, otherUser, streams[3].id); err != nil {
		t.Fatal(err)
	}

	pulls, err := q.ListTenantPullSourcesForInventory(ctx, ListTenantPullSourcesForInventoryParams{TenantID: tenant, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pulls) != 1 || pulls[0].StreamID != streams[0].id {
		t.Fatalf("pull sources = %+v, want only the tenant's live pull stream", pulls)
	}
	mists, err := q.ListTenantMistSourcesForInventory(ctx, ListTenantMistSourcesForInventoryParams{TenantID: tenant, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(mists) != 1 || mists[0].SourceKind != "exec" {
		t.Fatalf("mist sources = %+v", mists)
	}
	pushes, err := q.ListTenantPushTargetsForInventory(ctx, ListTenantPushTargetsForInventoryParams{TenantID: tenant, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pushes) != 1 || pushes[0].TargetUri != "enc-a" || pushes[0].Platform != "twitch" {
		t.Fatalf("push targets = %+v", pushes)
	}
	totals, err := q.GetTenantArtifactTotals(ctx, GetTenantArtifactTotalsParams{TenantID: tenant, Since: old.AddDate(0, 1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if totals.ClipCount != 2 || totals.ClipBytes != 500 || totals.ClipCreated != 1 || totals.DvrCount != 0 || totals.VodCount != 0 {
		t.Fatalf("totals = %+v", totals)
	}
}
