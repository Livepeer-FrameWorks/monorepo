//go:build schema_verify

package grpc

import (
	"slices"
	"testing"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

func TestTenantErasureBlockers_RealPG(t *testing.T) {
	baseline, err := dbsql.Content.ReadFile("schema/quartermaster.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, _, ok := dockerpg.OpenNativePostgresBaseline(t, "quartermaster_erasure", baseline)
	if !ok {
		db = openQuartermasterRealPG(t, "tenant-erasure")
	}
	server := &QuartermasterServer{db: db}
	tenantID, otherTenant, system := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(t.Context(), query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	expect := func(tenant string, want ...string) {
		t.Helper()
		blockers, readErr := server.erasureBlockers(t.Context(), tenant)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var got []string
		for _, blocker := range blockers {
			got = append(got, blocker.GetCode()+": "+blocker.GetDetail())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("blockers = %q, want %q", got, want)
		}
	}
	expect(tenantID)
	exec(`INSERT INTO quartermaster.tenants(id,name) VALUES($1,'Tenant'),($2,'Other'),($3,'System')`, tenantID, otherTenant, system)
	exec(`INSERT INTO quartermaster.bootstrap_tenant_aliases(alias,tenant_id) VALUES('frameworks',$1)`, system)
	exec(`INSERT INTO quartermaster.infrastructure_clusters(cluster_id,cluster_name,cluster_type,base_url,owner_tenant_id,cluster_class,deployment_model,is_active,is_platform_official) VALUES
		('active','active','edge','a.example',$1,'tenant_private','self-hosted',true,false),
		('official','official','edge','o.example',$1,'platform_official','shared',false,true),
		('retired','retired','edge','r.example',$1,'tenant_private','self-hosted',false,false),
		('shared','shared','edge','s.example',$1,'tenant_private','self-hosted',false,false),
		('other','other','edge','x.example',$2,'tenant_private','self-hosted',true,false)`, tenantID, otherTenant)
	exec(`INSERT INTO quartermaster.infrastructure_nodes(node_id,cluster_id,node_name,node_type,status) VALUES
		('gone','retired','gone','edge','evicted'),('left','retired','left','edge','offline'),('foreign','other','foreign','edge','active')`)
	exec(`INSERT INTO quartermaster.tenant_cluster_access(tenant_id,cluster_id,access_source) VALUES($1,'retired','owner'),($2,'shared','private_invite')`, tenantID, otherTenant)
	expect(tenantID,
		"owned_clusters: cluster active of the account is still in use",
		"owned_clusters: cluster official of the account is still in use",
		"owned_clusters: cluster shared of the account is still in use; other accounts with access: 1",
		"owned_nodes: node left in cluster retired still belongs to the account")
	expect(system, "system_tenant: this tenant runs the platform")

	exec(`UPDATE quartermaster.infrastructure_clusters SET is_active=false,is_platform_official=false WHERE owner_tenant_id=$1`, tenantID)
	exec(`UPDATE quartermaster.tenant_cluster_access SET is_active=false WHERE tenant_id=$1`, otherTenant)
	exec(`UPDATE quartermaster.infrastructure_nodes SET status='retired' WHERE node_id='left'`)
	expect(tenantID)

	exec(`INSERT INTO quartermaster.tls_bundles(bundle_id,cluster_id,email) VALUES('own','retired','own@example.test'),('theirs','other','Ops@example.test')`)
	held, elsewhere, err := server.tenantErasure().Addresses(t.Context(), tenantID, []string{"own@example.test", "ops@example.test"})
	if err != nil || len(held) != 0 || !slices.Equal(elsewhere, []string{"ops@example.test"}) {
		t.Fatalf("addresses = %v, elsewhere %v, %v", held, elsewhere, err)
	}
}
