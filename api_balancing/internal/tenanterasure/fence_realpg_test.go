//go:build schema_verify

package tenanterasure

import (
	"database/sql"
	"slices"
	"testing"

	_ "github.com/lib/pq"

	"frameworks/api_balancing/internal/database/foghorndb"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

const (
	erasedTenant = "11111111-1111-4111-8111-111111111111"
	otherTenant  = "22222222-2222-4222-8222-222222222222"
)

func openCellDatabase(t *testing.T) *sql.DB {
	t.Helper()
	baseline, err := dbsql.Content.ReadFile("schema/foghorn.sql")
	if err != nil {
		t.Fatal(err)
	}
	conn, _, ok := dockerpg.OpenNativePostgresBaseline(t, "tenanterasure", baseline)
	if !ok {
		t.Skipf("%s is not set; scripts/run-postgres-contract-fixture.sh starts a server", dockerpg.PostgresDSNEnv)
	}
	return conn
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// Every table whose rows are deleted by their own tenant column refuses new
// rows of an erased tenant, so a writer added later cannot bring one back.
func TestEveryTenantTableRefusesAnErasedTenant_RealPG(t *testing.T) {
	db := openCellDatabase(t)
	registry, err := erasure.Load("foghorn")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range registry.TableNames() {
		table := registry.Tables[name]
		if table.Rule != erasure.RuleDelete || len(table.Tenant) != 1 || table.Tenant[0].Column != "tenant_id" {
			continue
		}
		checked++
		if n := count(t, db, `SELECT count(*) FROM pg_trigger
			WHERE tgrelid = $1::regclass AND tgname = 'skip_erased_tenant' AND tgenabled = 'O'`, name); n != 1 {
			t.Errorf("%s accepts new rows of an erased tenant", name)
		}
	}
	if checked < 20 {
		t.Fatalf("checked %d tables; the registry no longer names tenants by tenant_id", checked)
	}
}

func TestErasedTenantCannotBeRecreated_RealPG(t *testing.T) {
	db := openCellDatabase(t)
	insertArtifact := func(hash, tenant string) {
		mustExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
			VALUES ($1, 'vod', $2::uuid, 'ready') ON CONFLICT (artifact_hash) DO NOTHING`, hash, tenant)
	}
	insertTrust := func(tenant string) {
		mustExec(t, db, `INSERT INTO foghorn.tenant_trust_levels (tenant_id, account_unverified)
			VALUES ($1::uuid, false) ON CONFLICT DO NOTHING`, tenant)
	}
	// The peer set leaves the tenant out while it is erased and afterwards.
	leftOut := func(when string) {
		t.Helper()
		erased, err := foghorndb.New(db).ListErasedTenants(t.Context(), []string{otherTenant, erasedTenant})
		if err != nil || !slices.Equal(erased, []string{erasedTenant}) {
			t.Errorf("%s: erased tenants = %v, %v; want only %s", when, erased, err, erasedTenant)
		}
	}
	mustExec(t, db, `INSERT INTO foghorn.tenant_erasures (tenant_id) VALUES ($1::uuid)`, erasedTenant)
	leftOut("open erasure")
	insertArtifact("late-discovery", erasedTenant)
	insertArtifact("other-video", otherTenant)
	if n := count(t, db, `SELECT count(*) FROM foghorn.artifacts WHERE tenant_id = $1::uuid`, erasedTenant); n != 0 {
		t.Errorf("a tenant being erased got %d new artifacts", n)
	}
	if n := count(t, db, `SELECT count(*) FROM foghorn.artifacts WHERE tenant_id = $1::uuid`, otherTenant); n != 1 {
		t.Errorf("the other tenant has %d artifacts, want 1", n)
	}

	insertTrust(erasedTenant)
	if n := count(t, db, `SELECT count(*) FROM foghorn.tenant_trust_levels WHERE tenant_id = $1::uuid`, erasedTenant); n != 1 {
		t.Errorf("rows the running erasure still needs were refused")
	}
	mustExec(t, db, `DELETE FROM foghorn.tenant_trust_levels`)
	mustExec(t, db, `UPDATE foghorn.tenant_erasures SET closed_at = NOW()`)
	leftOut("closed erasure")
	insertTrust(erasedTenant)
	insertTrust(otherTenant)
	if n := count(t, db, `SELECT count(*) FROM foghorn.tenant_trust_levels WHERE tenant_id = $1::uuid`, erasedTenant); n != 0 {
		t.Errorf("an erased tenant got %d new rows", n)
	}
	if n := count(t, db, `SELECT count(*) FROM foghorn.tenant_trust_levels WHERE tenant_id = $1::uuid`, otherTenant); n != 1 {
		t.Errorf("the other tenant has %d rows, want 1", n)
	}
}
