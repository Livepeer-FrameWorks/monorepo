//go:build schema_verify

package grpc

import (
	"slices"
	"testing"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/google/uuid"
)

// Chandler withholds the thumbnails of every asset made from a blocked stream
// and of every asset of a suspended tenant, DVR chapters included. Assets of
// other streams and tenants stay public.
func TestWithheldAssetKeysCoverDerivedAssets_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	type seeded struct{ stream, clip, dvr, chapter, vod string }
	seed := func(tenant string) seeded {
		t.Helper()
		user, stream := uuid.NewString(), uuid.NewString()
		short := stream[:8]
		s := seeded{stream: stream, clip: "clip" + short, dvr: "dvr" + short, chapter: "chap" + short, vod: "vod" + short}
		exec(`INSERT INTO commodore.users(id,tenant_id,email,is_active) VALUES($1,$2,$3,true)`, user, tenant, user+"@withheld.test")
		exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,internal_name,stream_key,playback_id,title) VALUES($1,$2,$3,$4::text,$4::text,$4::text,'withheld')`, stream, tenant, user, "withheld-"+stream)
		exec(`INSERT INTO commodore.clips(tenant_id,user_id,stream_id,clip_hash,internal_name,playback_id,start_time,duration) VALUES($1,$2,$3,$4::text,$4::text,$4::text,0,1000)`, tenant, user, stream, s.clip)
		exec(`INSERT INTO commodore.dvr_recordings(tenant_id,user_id,stream_id,dvr_hash,internal_name,playback_id,stream_internal_name) VALUES($1,$2,$3,$4::text,$4::text,$4::text,$5)`, tenant, user, stream, s.dvr, "withheld-"+stream)
		exec(`INSERT INTO commodore.dvr_chapter_playback(chapter_id,tenant_id,playback_id,artifact_hash,dvr_hash) VALUES($1::text,$2,$1::text,$1::text,$3)`, s.chapter, tenant, s.dvr)
		exec(`INSERT INTO commodore.vod_assets(tenant_id,user_id,stream_id,vod_hash,internal_name,playback_id,filename) VALUES($1,$2,$3,$4::text,$4::text,$4::text,'match.mp4')`, tenant, user, stream, s.vod)
		return s
	}
	blockedTenant, suspendedTenant, otherTenant := uuid.NewString(), uuid.NewString(), uuid.NewString()
	blocked, sibling := seed(blockedTenant), seed(blockedTenant)
	suspended := seed(suspendedTenant)
	other := seed(otherTenant)
	exec(`INSERT INTO commodore.stream_operator_blocks(stream_id,tenant_id,reason,blocked_by) VALUES($1,$2,'piracy','operator')`, blocked.stream, blockedTenant)
	// Inserting the tenant's user already created its account state row.
	exec(`INSERT INTO commodore.tenant_account_states(tenant_id,suspended_at,suspended_by,suspension_reason) VALUES($1,NOW(),'operator','abuse')
		ON CONFLICT (tenant_id) DO UPDATE SET suspended_at=EXCLUDED.suspended_at, suspended_by=EXCLUDED.suspended_by, suspension_reason=EXCLUDED.suspension_reason`, suspendedTenant)

	keys, err := commodoredb.New(db).ListWithheldAssetKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []seeded{blocked, suspended} {
		for _, key := range []string{s.stream, s.clip, s.dvr, s.chapter, s.vod} {
			if !slices.Contains(keys, key) {
				t.Errorf("asset %s is not withheld", key)
			}
		}
	}
	for _, s := range []seeded{sibling, other} {
		for _, key := range []string{s.stream, s.clip, s.dvr, s.chapter, s.vod} {
			if slices.Contains(keys, key) {
				t.Errorf("asset %s of an unmoderated stream is withheld", key)
			}
		}
	}
}
