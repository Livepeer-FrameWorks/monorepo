//go:build schema_verify

package control

import (
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// Listing the managed streams of a cell reads those streams, not every stream and artifact the cell holds authority for.
func TestManagedStreamListReadsOnlyManagedStreams_RealPG(t *testing.T) {
	conn := startRealPG(t)
	conn.SetMaxOpenConns(1)
	for _, statement := range []string{
		`INSERT INTO foghorn.media_authorities
   (authority_kind,authority_id,authority_version,signer_key_id,audience_cell_id,issued_at,refresh_after,valid_until,payload_sha256,signed_envelope,payload)
   SELECT 'media_object','object-'||n,1,'key','cell',NOW(),NOW()+INTERVAL '1 hour',NOW()+INTERVAL '2 hours',decode(repeat('00',32),'hex'),'\x00','\x00'
   FROM generate_series(1,20000) n`,
		`INSERT INTO foghorn.media_object_authority_projection
   (authority_id,authority_version,object_kind,tenant_id,internal_name,playback_id,lifecycle,playback_policy_kind,playback_policy,
    stream_id,ingest_mode,artifact_id,artifact_hash,artifact_kind,valid_until)
   SELECT 'object-'||n,1,CASE WHEN live THEN 'live_stream' ELSE 'artifact' END,gen_random_uuid(),'name-'||n,'play-'||n,'active','public','\x00',
          CASE WHEN live THEN gen_random_uuid() END,CASE WHEN live THEN CASE WHEN n%1000=0 THEN 'mist_native' ELSE 'push' END END,
          CASE WHEN NOT live THEN 'artifact-'||n END,CASE WHEN NOT live THEN 'hash-'||n END,CASE WHEN NOT live THEN 'vod' END,NOW()+INTERVAL '2 hours'
   FROM (SELECT n, n%10=0 AS live FROM generate_series(1,20000) n) s`,
		`ANALYZE`,
	} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	read := func() int {
		if _, err := conn.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		return countRows(t, conn, `SELECT (SELECT seq_tup_read FROM pg_stat_user_tables WHERE relname = 'media_object_authority_projection')
			+ (SELECT SUM(idx_tup_read) FROM pg_stat_user_indexes WHERE relname = 'media_object_authority_projection')::bigint`)
	}
	before := read()
	listed, err := foghorndb.New(conn).ListLocalManagedStreamAuthorities(t.Context())
	if err != nil || len(listed) != 20 {
		t.Fatalf("listed %d managed streams, err=%v, want 20", len(listed), err)
	}
	if rows := read() - before; rows > 40 {
		t.Errorf("listing 20 managed streams read %d projections, want at most 40", rows)
	}
}
