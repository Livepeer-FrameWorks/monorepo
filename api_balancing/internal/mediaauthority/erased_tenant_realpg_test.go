//go:build schema_verify

package mediaauthority

import (
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

// An authority that arrives after the account was erased is acknowledged, so
// the control plane stops sending it, and leaves no row.
func TestErasedTenantKeepsNoAuthority_RealPG(t *testing.T) {
	schema, err := dbsql.Content.ReadFile("schema/foghorn.sql")
	if err != nil {
		t.Fatal(err)
	}
	conn, _, ok := dockerpg.OpenNativePostgresBaseline(t, "mediaauthority", schema)
	if !ok {
		conn = startMediaAuthorityRealPG(t)
	}
	tenantAuthority, trust, _ := storeFixture(t, "cell-a")
	store, err := NewStore(conn, "cell-a", trust)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return storeFixtureNow.Add(time.Minute) }
	object, _ := signedArtifactFixture(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, 2)
	first, err := store.Apply(t.Context(), object)
	if err != nil || first.Status != ApplyStatusApplied {
		t.Fatalf("before the erasure: %+v, %v", first, err)
	}
	for _, statement := range []string{
		`INSERT INTO foghorn.tenant_erasures (tenant_id, closed_at) VALUES ('` + first.TenantID + `', NOW())`,
		`DELETE FROM foghorn.media_authorities`, `DELETE FROM foghorn.media_authority_apply_audit`, `DELETE FROM foghorn.media_object_authority_projection`,
	} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	for name, encoded := range map[string][]byte{"tenant": tenantAuthority, "object": object} {
		result, err := store.Apply(t.Context(), encoded)
		if err != nil || result.Status != ApplyStatusDuplicate {
			t.Errorf("%s authority after the erasure: %+v, %v; want an acknowledged duplicate", name, result, err)
		}
	}
	var rows int
	if err := conn.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM foghorn.media_authorities) + (SELECT count(*) FROM foghorn.media_authority_apply_audit)
		+ (SELECT count(*) FROM foghorn.media_object_authority_projection) + (SELECT count(*) FROM foghorn.tenant_authority_projection)`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d authority rows came back", rows)
	}
}
