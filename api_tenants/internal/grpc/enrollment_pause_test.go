package grpc

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// enrollmentPauseQuery exempts only accounts whose tier is enterprise.
const enrollmentPauseQuery = `(?s)EnrollmentPausedFor.*FROM quartermaster\.enrollment_pause.*bool_and\(COALESCE\(t\.deployment_tier = 'enterprise', FALSE\)\)`

func expectEnrollmentPause(mock sqlmock.Sqlmock, paused bool) {
	mock.ExpectQuery(enrollmentPauseQuery).WillReturnRows(sqlmock.NewRows([]string{"paused"}).AddRow(paused))
}

// During a pause each way to create a cluster or to enroll a machine for the
// first time is refused in its own transaction before it writes.
func TestEnrollmentPauseRefusesNewClustersAndMachines(t *testing.T) {
	const account = "11111111-1111-4111-8111-111111111111"
	ptr := func(s string) *string { return &s }
	expires := time.Now().Add(time.Hour)
	exists := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	}
	for _, op := range []struct {
		name   string
		args   []any
		expect func(sqlmock.Sqlmock)
		after  func(sqlmock.Sqlmock)
		call   func(*QuartermasterServer) error
	}{
		{"first edge enrollment", []any{`{"` + account + `"}`, "cluster-1"}, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`kind = 'edge_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("token-id", account, "cluster-1", nil, int32(0), expires, nil))
			expectActiveEnrollmentScope(mock, "cluster-1", account)
			mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).WillReturnError(sql.ErrNoRows)
			expectNoTerminalIdentity(mock)
		}, nil, func(s *QuartermasterServer) error {
			_, err := s.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{
				Token: "t", Hostname: "edge-new", NodeIdentityPublicKeyEd25519: bytes.Repeat([]byte{1}, 32),
			})
			return err
		}},
		{"first infrastructure enrollment", []any{`{"` + account + `"}`, "cluster-1"}, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`kind = 'infrastructure_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip", "metadata"}).
				AddRow("token-id", account, "cluster-1", nil, int32(0), expires, nil, "{}"))
			expectSuspension(mock, false)
			mock.ExpectQuery(`FROM quartermaster.infrastructure_nodes`).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(`wireguard_public_key`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		}, nil, func(s *QuartermasterServer) error {
			_, err := s.BootstrapInfrastructureNode(context.Background(), &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "edge", WireguardPublicKey: ptr("key")})
			return err
		}},
		{"new node registration", []any{"{}", "cluster-1"}, func(mock sqlmock.Sqlmock) {
			exists(mock)
			mock.ExpectBegin()
			expectSuspension(mock, false)
		}, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).WithArgs("node-new").WillReturnError(sql.ErrNoRows)
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateNode(serviceCtx(), &quartermasterpb.CreateNodeRequest{NodeId: "node-new", ClusterId: "cluster-1"})
			return err
		}},
		{"cluster of a tenant", []any{`{"` + account + `"}`, ""}, func(mock sqlmock.Sqlmock) {
			exists(mock)
			mock.ExpectBegin()
			expectSuspension(mock, false)
		}, nil, func(s *QuartermasterServer) error {
			_, err := s.CreateCluster(serviceCtx(), &quartermasterpb.CreateClusterRequest{ClusterId: "cluster-new", ClusterType: "edge", OwnerTenantId: ptr(account)})
			return err
		}},
		{"cluster of nobody", []any{`{""}`, ""}, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
		}, nil, func(s *QuartermasterServer) error {
			_, err := s.CreateCluster(serviceCtx(), &quartermasterpb.CreateClusterRequest{ClusterId: "cluster-new", ClusterType: "edge"})
			return err
		}},
		{"private cluster", []any{`{"` + account + `"}`, ""}, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`RETURNING max_owned_clusters, is_provider`).
				WillReturnRows(sqlmock.NewRows([]string{"max_owned_clusters", "is_provider", "suspended"}).AddRow(1, false, false))
		}, nil, func(s *QuartermasterServer) error {
			return s.createOwnedPrivateCluster(context.Background(), ownedPrivateClusterCreate{tenantID: account, clusterID: "cluster-new"})
		}},
	} {
		t.Run(op.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			op.expect(mock)
			args := mock.ExpectQuery(enrollmentPauseQuery)
			args.WithArgs(op.args[0], op.args[1]).WillReturnRows(sqlmock.NewRows([]string{"paused"}).AddRow(true))
			if op.after != nil {
				op.after(mock)
			}
			mock.ExpectRollback()
			err := op.call(srv)
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "paused") {
				t.Errorf("%v, want the pause refusal", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A mesh agent registers its node again at every start. During a pause that
// still succeeds for a node that exists.
func TestEnrollmentPauseLetsAnExistingNodeRegisterAgain(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectBegin()
	expectSuspension(mock, false)
	expectEnrollmentPause(mock, true)
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("cluster-1", "active"))
	mock.ExpectExec(`INSERT INTO quartermaster\.infrastructure_nodes`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT n\.id, n\.node_id`).WillReturnError(sql.ErrNoRows)
	if _, err := srv.CreateNode(serviceCtx(), &quartermasterpb.CreateNodeRequest{NodeId: "node-1", ClusterId: "cluster-1"}); status.Code(err) == codes.FailedPrecondition {
		t.Fatalf("existing node was refused: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminEnrollmentPauseLifecycle(t *testing.T) {
	ctx := fingerprintOperatorCtx()
	columns := []string{"reason", "paused_by", "paused_at", "expires_at"}
	at := time.Unix(1_700_000_000, 0).UTC()

	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery("PauseEnrollment").WithArgs("wave", sqlmock.AnyArg(), nil).
		WillReturnRows(sqlmock.NewRows(columns).AddRow("wave", "op-1", at, nil))
	mock.ExpectExec("RecordEnrollmentPauseAudit").WithArgs("paused", sqlmock.AnyArg(), "wave", nil).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO quartermaster.service_event_outbox").WithArgs(platformAction("enrollment_paused", "wave")...).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("event-1"))
	mock.ExpectCommit()
	paused, err := srv.AdminPauseEnrollment(ctx, &quartermasterpb.AdminPauseEnrollmentRequest{Reason: " wave "})
	if err != nil || !paused.GetChanged() || paused.GetPause().GetReason() != "wave" || paused.GetPause().GetExpiresAt() != nil {
		t.Fatalf("pause = %v, %v", paused, err)
	}

	mock.ExpectQuery("GetEnrollmentPause").WillReturnRows(sqlmock.NewRows(columns).AddRow("wave", "op-1", at, at.Add(time.Hour)))
	state, err := srv.AdminGetEnrollmentPause(ctx, &quartermasterpb.AdminGetEnrollmentPauseRequest{})
	if err != nil || !state.GetPause().GetPausedAt().AsTime().Equal(at) || !state.GetPause().GetExpiresAt().AsTime().Equal(at.Add(time.Hour)) {
		t.Fatalf("state = %v, %v", state, err)
	}

	mock.ExpectBegin()
	mock.ExpectQuery("ResumeEnrollment").WillReturnRows(sqlmock.NewRows([]string{"was_paused"}).AddRow(true))
	mock.ExpectExec("RecordEnrollmentPauseAudit").WithArgs("resumed", sqlmock.AnyArg(), "over", nil).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO quartermaster.service_event_outbox").WithArgs(platformAction("enrollment_resumed", "over")...).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("event-1"))
	mock.ExpectCommit()
	resumed, err := srv.AdminResumeEnrollment(ctx, &quartermasterpb.AdminResumeEnrollmentRequest{Reason: "over"})
	if err != nil || !resumed.GetChanged() || resumed.GetPause() != nil {
		t.Fatalf("resume = %v, %v", resumed, err)
	}

	mock.ExpectBegin()
	mock.ExpectQuery("ResumeEnrollment").WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()
	again, err := srv.AdminResumeEnrollment(ctx, &quartermasterpb.AdminResumeEnrollmentRequest{Reason: "over"})
	if err != nil || again.GetChanged() {
		t.Fatalf("second resume = %v, %v", again, err)
	}

	mock.ExpectQuery("GetEnrollmentPause").WillReturnError(sql.ErrNoRows)
	if state, err = srv.AdminGetEnrollmentPause(ctx, &quartermasterpb.AdminGetEnrollmentPauseRequest{}); err != nil || state.GetPause() != nil {
		t.Fatalf("default state = %v, %v; want no pause", state, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminEnrollmentPauseRefusals(t *testing.T) {
	srv, _, _ := newMockQuartermasterServer(t)
	for name, ctx := range map[string]context.Context{"tenant owner": fingerprintTenantOwnerCtx(), "service": fingerprintServiceCtx(), "nobody": context.Background()} {
		if _, err := srv.AdminPauseEnrollment(ctx, &quartermasterpb.AdminPauseEnrollmentRequest{Reason: "r"}); err == nil {
			t.Errorf("%s paused enrollment", name)
		}
		if _, err := srv.AdminGetEnrollmentPause(ctx, &quartermasterpb.AdminGetEnrollmentPauseRequest{}); err == nil {
			t.Errorf("%s read the pause", name)
		}
		if _, err := srv.AdminResumeEnrollment(ctx, &quartermasterpb.AdminResumeEnrollmentRequest{Reason: "r"}); err == nil {
			t.Errorf("%s lifted the pause", name)
		}
	}
	ctx := fingerprintOperatorCtx()
	for name, req := range map[string]*quartermasterpb.AdminPauseEnrollmentRequest{
		"no reason": {Reason: " "}, "past expiry": {Reason: "r", ExpiresAt: timestamppb.New(time.Now().Add(-time.Minute))},
	} {
		if _, err := srv.AdminPauseEnrollment(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
	if _, err := srv.AdminResumeEnrollment(ctx, &quartermasterpb.AdminResumeEnrollmentRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("resume without a reason: %v", err)
	}
}

// platformAction matches the outbox row of an operator action: platform scope,
// no tenant, and a payload without the operator's reason.
func platformAction(action, reason string) []driver.Value {
	args := make([]driver.Value, 0, 8)
	for range 7 {
		args = append(args, sqlmock.AnyArg())
	}
	return append(args, operatorActionPayload{action: action, reason: reason})
}

type operatorActionPayload struct{ action, reason string }

func (p operatorActionPayload) Match(value driver.Value) bool {
	raw, _ := value.(string)
	return strings.Contains(raw, p.action) && !strings.Contains(raw, p.reason)
}

// expectEnrollmentEvent expects the outbox row of an enrollment event. Its
// payload must not hold the token.
func expectEnrollmentEvent(mock sqlmock.Sqlmock, eventType, tenantID string) {
	mock.ExpectQuery("INSERT INTO quartermaster.service_event_outbox").
		WithArgs(sqlmock.AnyArg(), eventType, tenantID, "tenant", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			operatorActionPayload{action: eventType, reason: "bt_"}).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("event-1"))
}
