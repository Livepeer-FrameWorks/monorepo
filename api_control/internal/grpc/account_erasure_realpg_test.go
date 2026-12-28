//go:build schema_verify

package grpc

import (
	"database/sql"
	"slices"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
)

func openErasureDatabase(t *testing.T) *sql.DB {
	t.Helper()
	baseline, err := dbsql.Content.ReadFile("schema/commodore.sql")
	if err != nil {
		t.Fatal(err)
	}
	if db, _, ok := dockerpg.OpenNativePostgresBaseline(t, "erasure_request", baseline); ok {
		return db
	}
	return startCommodoreRealPG(t)
}

func TestAccountErasureRequest_RealPG(t *testing.T) {
	db := openErasureDatabase(t)
	// The migration runs again on a schema that has the tables.
	migration, err := dbsql.Content.ReadFile("migrations/commodore/v0.3.26/expand/001_account_erasures.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), string(migration)); err != nil {
		t.Fatalf("migration is not rerun-safe: %v", err)
	}
	server := &CommodoreServer{db: db, logger: logrus.New()}
	tenantID, otherTenant := uuid.NewString(), uuid.NewString()
	read := func(tenant string) *commodorepb.AccountErasure {
		t.Helper()
		state, readErr := server.tenantAccountState(t.Context(), tenant)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return state.GetErasure()
	}
	if got := read(tenantID); got != nil {
		t.Fatalf("erasure without a request = %v", got)
	}
	for name, statement := range map[string]string{
		"an address as reference":   `INSERT INTO commodore.account_erasures(tenant_id,reference,verification_method,requested_by) VALUES($1,'someone@example.com','email reply','op')`,
		"no verification method":    `INSERT INTO commodore.account_erasures(tenant_id,reference,verification_method,requested_by) VALUES($1,'T-1',' ','op')`,
		"completed without a date":  `INSERT INTO commodore.account_erasures(tenant_id,reference,verification_method,requested_by,state) VALUES($1,'T-1','email reply','op','completed')`,
		"a service without request": `INSERT INTO commodore.account_erasure_services(tenant_id,service,stage) VALUES($1,'purser',1)`,
	} {
		if _, err := db.ExecContext(t.Context(), statement, tenantID); err == nil {
			t.Errorf("the schema accepts %s", name)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO commodore.account_erasures(tenant_id,reference,verification_method,requested_by) VALUES($1,'T-1','email reply','op')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO commodore.account_erasure_services(tenant_id,service,stage,state,completed_at) VALUES($1,'purser',1,'completed',NOW())`, tenantID); err == nil {
		t.Error("the schema accepts a completed service without a recount")
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO commodore.account_erasure_services(tenant_id,service,cell_id,stage,rows_deleted,rows_kept,kept_until) VALUES($1,'purser','',2,2,3,NOW()+INTERVAL '1 year'),($1,'foghorn','cell-b',1,0,0,NULL),($1,'foghorn','cell-a',1,0,0,NULL)`, tenantID); err != nil {
		t.Fatal(err)
	}
	got := read(tenantID)
	if got.GetState() != "requested" || got.GetReference() != "T-1" || got.GetVerificationMethod() != "email reply" || got.GetRequestedBy() != "op" || got.GetRequestedAt() == nil || got.GetStartedAt() != nil {
		t.Fatalf("erasure request = %v", got)
	}
	services := got.GetServices()
	if len(services) != 3 || services[0].GetCellId() != "cell-a" || services[1].GetCellId() != "cell-b" || services[2].GetService() != "purser" ||
		services[2].GetRowsDeleted() != 2 || services[2].GetRowsKept() != 3 || services[2].GetKeptUntil() == nil || services[2].GetState() != "pending" {
		t.Fatalf("services = %v", services)
	}
	if other := read(otherTenant); other != nil {
		t.Fatalf("another tenant sees %v", other)
	}
}

func TestTenantErasureBlockers_RealPG(t *testing.T) {
	db := openErasureDatabase(t)
	server := &CommodoreServer{db: db, logger: logrus.New()}
	tenantID := uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want ...string) {
		t.Helper()
		blockers, err := server.erasureBlockers(t.Context(), tenantID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, blocker := range blockers {
			got = append(got, blocker.GetCode())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("blockers = %q, want %q", got, want)
		}
	}
	exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified,platform_operator) VALUES($1,'operator@erasure.test',true,true,true)`, tenantID)
	expect("platform_operator", "account_open")
	exec(`UPDATE commodore.users SET is_active=false WHERE tenant_id=$1`, tenantID)
	expect("account_open")
	exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW(),closed_by='op' WHERE tenant_id=$1`, tenantID)
	expect()
	server.systemTenantID = uuid.MustParse(tenantID)
	expect("system_tenant")
}
