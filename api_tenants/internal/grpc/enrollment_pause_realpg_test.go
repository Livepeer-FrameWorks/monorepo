//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// The pause refuses the first enrollment of every account that is not
// Enterprise, keeps enrolled machines working, and leaves a suspended
// Enterprise account refused.
func TestEnrollmentPause_RealPG(t *testing.T) {
	f := &edgeEnrollmentFixture{db: openQuartermasterRealPG(t, "fw-enrollment-pause")}
	f.server = NewQuartermasterServer(f.db, logrus.New(), nil, nil, nil, nil, nil)
	f.server.SetEventTokenHasher(testEventTokenHasher(t))
	operator := fingerprintOperatorCtx()
	enroll := func(scope edgeEnrollmentScope, node string) codes.Code {
		_, err := f.server.BootstrapEdgeNode(context.Background(), f.enrollRequest(scope, node))
		return status.Code(err)
	}
	enterprise := func(scope edgeEnrollmentScope) edgeEnrollmentScope {
		f.exec(t, `UPDATE quartermaster.tenants SET deployment_tier = 'enterprise' WHERE id = $1::uuid`, scope.tenant)
		return scope
	}
	existing, newcomer := f.scope(t), f.scope(t)
	exempt, suspended := enterprise(f.scope(t)), enterprise(f.scope(t))
	f.exec(t, `UPDATE quartermaster.tenants SET operator_suspended_at = NOW() WHERE id = $1::uuid`, suspended.tenant)
	f.enroll(t, existing, "node-"+existing.cluster)

	if _, err := f.server.AdminPauseEnrollment(operator, &quartermasterpb.AdminPauseEnrollmentRequest{Reason: "wave"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		scope edgeEnrollmentScope
		node  string
		want  codes.Code
	}{
		{"new machine", newcomer, "node-" + newcomer.cluster, codes.FailedPrecondition},
		{"second machine of an existing cluster", existing, "second-" + existing.cluster, codes.FailedPrecondition},
		{"enterprise", exempt, "node-" + exempt.cluster, codes.OK},
		{"suspended enterprise", suspended, "node-" + suspended.cluster, codes.PermissionDenied},
	} {
		if got := enroll(tc.scope, tc.node); got != tc.want {
			t.Errorf("%s enrolls with %v, want %v", tc.name, got, tc.want)
		}
	}
	cluster := func(id, owner string) codes.Code {
		req := &quartermasterpb.CreateClusterRequest{ClusterId: id, ClusterName: id, ClusterType: "edge"}
		if owner != "" {
			req.OwnerTenantId = &owner
		}
		_, err := f.server.CreateCluster(serviceCtx(), req)
		return status.Code(err)
	}
	if got := cluster("new-of-nobody", ""); got != codes.FailedPrecondition {
		t.Errorf("cluster without an owner: %v", got)
	}
	if got := cluster("new-of-account", newcomer.tenant); got != codes.FailedPrecondition {
		t.Errorf("cluster of an ordinary account: %v", got)
	}
	if got := cluster("new-of-enterprise", exempt.tenant); got != codes.OK {
		t.Errorf("cluster of an Enterprise account: %v", got)
	}

	// An expired pause refuses nothing.
	f.exec(t, `UPDATE quartermaster.enrollment_pause SET expires_at = NOW() - INTERVAL '1 second'`)
	if got := enroll(newcomer, "node-"+newcomer.cluster); got != codes.OK {
		t.Errorf("enrollment after the pause expired: %v", got)
	}
	state, err := f.server.AdminGetEnrollmentPause(operator, &quartermasterpb.AdminGetEnrollmentPauseRequest{})
	if err != nil || state.GetPause() != nil {
		t.Errorf("expired pause is shown as %v, %v", state.GetPause(), err)
	}
	var audited int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM quartermaster.enrollment_pause_audit WHERE action = 'paused' AND reason = 'wave'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audited pauses = %d, %v", audited, err)
	}
}
