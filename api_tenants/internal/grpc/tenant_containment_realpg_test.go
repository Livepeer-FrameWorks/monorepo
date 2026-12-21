//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTenantInfrastructureContainment_RealPG(t *testing.T) {
	db := openQuartermasterRealPG(t, "tenant-containment")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	const sent, received, accepted = "20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002", "20000000-0000-4000-8000-000000000003"
	const token, clusterToken, spent, foreign = "30000000-0000-4000-8000-000000000001", "30000000-0000-4000-8000-000000000002", "30000000-0000-4000-8000-000000000003", "30000000-0000-4000-8000-000000000004"
	const third = "10000000-0000-4000-8000-000000000009"
	exec(`INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid,'Contained'), ($2::uuid,'Other'), ($3::uuid,'Third')`, containedTenant, invitingTenant, third)
	exec(`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, deployment_model, is_platform_official) VALUES
		('own', 'own', 'edge', 'own.example', $1::uuid, 'tenant_private', 'self-hosted', false),
		('hosted', 'hosted', 'edge', 'hosted.example', $1::uuid, 'tenant_private', 'dedicated', false),
		('official', 'official', 'edge', 'official.example', $1::uuid, 'platform_official', 'shared', true),
		('other', 'other', 'edge', 'other.example', $2::uuid, 'tenant_private', 'self-hosted', false)`, containedTenant, invitingTenant)
	exec(`INSERT INTO quartermaster.infrastructure_nodes (node_id, cluster_id, node_name, node_type, status) VALUES
		('own-node','own','own-node','edge','active'), ('hosted-node','hosted','hosted-node','edge','active'),
		('official-node','official','official-node','edge','active'), ('other-node','other','other-node','edge','active')`)
	exec(`INSERT INTO quartermaster.bootstrap_tokens (id, token_hash, kind, tenant_id, cluster_id, usage_limit, usage_count, expires_at) VALUES
		($1::uuid,'h1','edge_node',$5::uuid,'own',NULL,0,NOW()+INTERVAL '1 hour'),
		($2::uuid,'h2','service',NULL,'own',5,1,NOW()+INTERVAL '1 hour'),
		($3::uuid,'h3','edge_node',$5::uuid,'own',1,1,NOW()+INTERVAL '1 hour'),
		($4::uuid,'h4','edge_node',$6::uuid,'other',NULL,0,NOW()+INTERVAL '1 hour')`, token, clusterToken, spent, foreign, containedTenant, invitingTenant)
	exec(`INSERT INTO quartermaster.cluster_invites (id, cluster_id, invited_tenant_id, status, created_by) VALUES
		($1::uuid,'own',$4::uuid,'pending',$4::uuid), ($2::uuid,'other',$5::uuid,'pending',$4::uuid), ($3::uuid,'own',$6::uuid,'accepted',$4::uuid)`, sent, received, accepted, invitingTenant, containedTenant, third)
	exec(`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source) VALUES ($1::uuid,'own','owner'), ($2::uuid,'own','private_invite')`, containedTenant, third)

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	server.SetEventTokenHasher(testEventTokenHasher(t))
	op := fingerprintOperatorCtx()
	read := func() *quartermasterpb.AdminGetTenantInfrastructureResponse {
		t.Helper()
		out, err := server.AdminGetTenantInfrastructure(op, &quartermasterpb.AdminGetTenantInfrastructureRequest{TenantId: containedTenant})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := read()
	if len(before.GetClusters()) != 2 || len(before.GetNodes()) != 1 || before.GetNodes()[0].GetNodeId() != "own-node" ||
		len(before.GetEnrollmentTokens()) != 2 || len(before.GetPendingInvites()) != 2 || len(before.GetAccess()) != 2 {
		t.Fatalf("inventory = %v", before)
	}

	changes := infrastructureChanges(server)
	for _, change := range []struct{ kind, target string }{
		{"enrollment token", token}, {"enrollment token", clusterToken}, {"invite", sent}, {"invite", received},
		{"cluster", "own"}, {"cluster", "hosted"},
	} {
		for _, want := range []bool{true, false} {
			result, err := changes[change.kind](op, infrastructureRequest(change.target))
			if err != nil || result.GetChanged() != want {
				t.Fatalf("%s %s: result=%v err=%v, want changed=%t", change.kind, change.target, result, err, want)
			}
		}
	}
	for kind, targets := range map[string][]string{
		"enrollment token": {foreign}, "cluster": {"other"}, "node": {"other-node"},
	} {
		for _, target := range targets {
			if _, err := changes[kind](op, infrastructureRequest(target)); status.Code(err) != codes.NotFound {
				t.Errorf("%s %s of another tenant: %v, want NotFound", kind, target, err)
			}
		}
	}
	for kind, target := range map[string]string{"cluster": "official", "node": "hosted-node"} {
		if _, err := changes[kind](op, infrastructureRequest(target)); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s %s: %v, want FailedPrecondition", kind, target, err)
		}
	}
	// The cluster is inactive by now; its node must still be evictable.
	if result, err := changes["node"](op, infrastructureRequest("own-node")); err != nil || !result.GetChanged() {
		t.Fatalf("authorize eviction: %v %v", result, err)
	}
	if _, err := server.UpdateNodeStatus(op, &quartermasterpb.UpdateNodeStatusRequest{NodeId: "own-node", Status: "evicted"}); err != nil {
		t.Fatalf("evict a node of a deactivated cluster: %v", err)
	}

	after := read()
	if len(after.GetEnrollmentTokens()) != 0 || len(after.GetPendingInvites()) != 0 || after.GetNodes()[0].GetStatus() != "evicted" {
		t.Fatalf("still usable: %v", after)
	}
	for _, cluster := range after.GetClusters() {
		if cluster.GetIsActive() {
			t.Errorf("cluster %s is still active", cluster.GetClusterId())
		}
	}
	if len(after.GetOperatorHistory()) != 7 {
		t.Errorf("operator history has %d entries, want 7", len(after.GetOperatorHistory()))
	}
	var leaked bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM quartermaster.operator_tenant_audit WHERE detail ? 'token_hash')`).Scan(&leaked); err != nil || leaked {
		t.Fatalf("token hash in the audit entry: %t %v", leaked, err)
	}
}
