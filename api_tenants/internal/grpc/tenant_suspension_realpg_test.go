//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestTenantSuspension_RealPG(t *testing.T) {
	verifyTenantSuspension(t, &edgeEnrollmentFixture{db: openQuartermasterRealPG(t, "fw-tenant-suspension")})
}

func TestTenantSuspension_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_tenant_suspension", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyTenantSuspension(t, &edgeEnrollmentFixture{db: db})
}

func verifyTenantSuspension(t *testing.T, f *edgeEnrollmentFixture) {
	t.Helper()
	f.server = NewQuartermasterServer(f.db, logrus.New(), nil, nil, nil, nil, nil)
	f.server.SetEventTokenHasher(testEventTokenHasher(t))
	ctx := context.Background()

	set := func(t *testing.T, tenant string, suspended bool, revision int64) *quartermasterpb.SetTenantOperatorSuspensionResponse {
		t.Helper()
		resp, err := f.server.SetTenantOperatorSuspension(serviceCtx(), &quartermasterpb.SetTenantOperatorSuspensionRequest{TenantId: tenant, Suspended: suspended, Revision: revision})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	enroll := func(scope edgeEnrollmentScope, node string) codes.Code {
		_, err := f.server.BootstrapEdgeNode(ctx, f.enrollRequest(scope, node))
		return status.Code(err)
	}
	resolve := func(node string) codes.Code {
		_, err := f.server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{PeerIp: "192.0.2.50", MachineIdSha256: ptr("machine-" + node)})
		return status.Code(err)
	}

	t.Run("suspension and unsuspension", func(t *testing.T) {
		scope, other := f.scope(t), f.scope(t)
		node, otherNode := "node-"+scope.cluster, "node-"+other.cluster
		f.enroll(t, scope, node)
		f.enroll(t, other, otherNode)
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET cluster_class = 'tenant_private', visibility = 'private' WHERE cluster_id = $1`, scope.cluster)
		f.exec(t, `INSERT INTO quartermaster.cluster_invites (cluster_id, invited_tenant_id, invite_token, created_by) VALUES
			($1::text, $2::uuid, $1::text || '-issued', $3::uuid), ($4::text, $3::uuid, $4::text || '-received', $2::uuid)`, scope.cluster, other.tenant, scope.tenant, other.cluster)

		resp := set(t, scope.tenant, true, 1)
		if !resp.GetApplied() || resp.GetRevokedEnrollmentTokens() != 1 || resp.GetRevokedInvites() != 2 {
			t.Errorf("suspension = %v, want one token and two invites revoked", resp)
		}
		if got := resolve(node); got != codes.PermissionDenied {
			t.Errorf("suspended node resolves with %v, want PermissionDenied", got)
		}
		if got := resolve(otherNode); got != codes.OK {
			t.Errorf("unaffected node resolves with %v, want OK", got)
		}
		if got := enroll(other, "second-"+other.cluster); got != codes.OK {
			t.Errorf("unaffected tenant enrolls with %v, want OK", got)
		}

		// A token written although the tenant is suspended is still refused, and
		// does not become usable afterwards.
		late := scope
		late.token = "late-" + scope.token
		f.token(t, late.token, scope.tenant, &scope.cluster)
		if got := enroll(late, "late-"+scope.cluster); got != codes.PermissionDenied {
			t.Errorf("late token enrolls with %v, want PermissionDenied", got)
		}

		set(t, scope.tenant, false, 2)
		if stale := set(t, scope.tenant, true, 1); stale.GetApplied() || stale.GetSuspended() || stale.GetRevision() != 2 {
			t.Errorf("late suspension = %v, want no change", stale)
		}
		for _, revoked := range []edgeEnrollmentScope{scope, late} {
			if got := enroll(revoked, "after-"+scope.cluster); got != codes.Unauthenticated {
				t.Errorf("revoked token enrolls with %v after unsuspension, want Unauthenticated", got)
			}
		}
		if got := resolve(node); got != codes.OK {
			t.Errorf("node resolves with %v after unsuspension, want OK", got)
		}
		var pending int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM quartermaster.cluster_invites WHERE status = 'pending' AND cluster_id IN ($1, $2)`, scope.cluster, other.cluster).Scan(&pending); err != nil || pending != 0 {
			t.Errorf("pending invites after unsuspension = %d, %v, want 0", pending, err)
		}
		// A withdrawn invite does not stop the owner from inviting again.
		if _, err := f.server.CreateClusterInvite(serviceCtx(), &quartermasterpb.CreateClusterInviteRequest{ClusterId: scope.cluster, OwnerTenantId: scope.tenant, InvitedTenantId: other.tenant}); err != nil {
			t.Errorf("new invite after a withdrawn one: %v", err)
		}
	})

	t.Run("suspension of the cluster owner refuses another tenant's token", func(t *testing.T) {
		owner, guest := f.scope(t), f.scope(t)
		guest.token = "guest-" + guest.token
		f.token(t, guest.token, guest.tenant, &owner.cluster)
		f.exec(t, `UPDATE quartermaster.tenants SET operator_suspended_at = NOW() WHERE id = $1::uuid`, owner.tenant)
		if got := enroll(guest, "guest-"+owner.cluster); got != codes.PermissionDenied {
			t.Errorf("enrollment in a suspended owner's cluster = %v, want PermissionDenied", got)
		}
	})

	t.Run("suspension that commits during an enrollment", func(t *testing.T) {
		scope := f.scope(t)
		node := "race-" + scope.cluster
		err, early := f.commitDuring(t, `UPDATE quartermaster.tenants SET operator_suspended_at = NOW() WHERE id = $1::uuid`, []any{scope.tenant}, func() error {
			_, enrollErr := f.server.BootstrapEdgeNode(ctx, f.enrollRequest(scope, node))
			return enrollErr
		})
		if early || status.Code(err) != codes.PermissionDenied || f.nodeExists(t, node) {
			t.Errorf("enrollment = %v, finished early %v, want PermissionDenied after the suspension", err, early)
		}
	})

	t.Run("closed tenant stays closed", func(t *testing.T) {
		scope := f.scope(t)
		f.exec(t, `UPDATE quartermaster.tenants SET is_active = FALSE WHERE id = $1::uuid`, scope.tenant)
		set(t, scope.tenant, true, 1)
		set(t, scope.tenant, false, 2)
		resp, err := f.server.ValidateTenant(serviceCtx(), &quartermasterpb.ValidateTenantRequest{TenantId: scope.tenant})
		if err != nil || resp.GetValid() || resp.GetOperatorSuspended() {
			t.Errorf("closed tenant after unsuspension = %v, %v, want invalid and not suspended", resp, err)
		}
	})
}
