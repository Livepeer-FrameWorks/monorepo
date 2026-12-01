package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	lockTarget    = `SELECT TRUE FROM quartermaster\.cluster_release_targets[\s\S]*FOR UPDATE$`
	unpauseTarget = `UPDATE quartermaster\.cluster_release_targets SET\s+paused = false,\s+updated_at = GREATEST\(NOW\(\), updated_at \+ INTERVAL '1 microsecond'\)\s+WHERE cluster_id = \$1\s+RETURNING`
)

func readTarget(cluster, version string, paused bool) *quartermasterpb.ClusterReleaseTarget {
	return &quartermasterpb.ClusterReleaseTarget{ClusterId: cluster, Channel: "stable", TargetVersion: version,
		RolloutPlanJson: `{"batch_size": 12345678901234567890}`, Paused: paused, UpdatedAt: timestamppb.New(conditionalTargetRead)}
}

// unpauseRequest unpauses cluster-b. cluster-a is unpaused on the same
// release, and the operator confirmed that they checked it. The targets are
// not sent in the order in which they must be locked.
func unpauseRequest() *quartermasterpb.SetClusterReleaseTargetRequest {
	return &quartermasterpb.SetClusterReleaseTargetRequest{Unpause: &quartermasterpb.UnpauseClusterReleaseTarget{
		ClusterId: "cluster-b",
		Expected: []*quartermasterpb.ClusterReleaseTarget{
			readTarget("cluster-c", "v1.0.0", false), readTarget("cluster-b", "v2.0.0", true), readTarget("cluster-a", "v2.0.0", false),
		},
		CheckedClusterIds: []string{"cluster-a"},
	}}
}

func expectLocks(mock sqlmock.Sqlmock, upTo string) {
	for _, target := range []*quartermasterpb.ClusterReleaseTarget{
		readTarget("cluster-a", "v2.0.0", false), readTarget("cluster-b", "v2.0.0", true), readTarget("cluster-c", "v1.0.0", false),
	} {
		lock := mock.ExpectQuery(lockTarget).WithArgs(target.GetClusterId(), "stable", target.GetTargetVersion(),
			target.GetRolloutPlanJson(), target.GetPaused(), conditionalTargetRead)
		if target.GetClusterId() == upTo {
			lock.WillReturnError(sql.ErrNoRows)
			return
		}
		lock.WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	}
}

func expectUnpause(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(unpauseTarget).WithArgs("cluster-b")
}

func unpausedRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"cluster_id", "channel", "target_version", "rollout_plan", "paused", "updated_at"}).
		AddRow("cluster-b", "stable", "v2.0.0", `{"batch_size": 12345678901234567890}`, false, conditionalTargetRead)
}

// Every refusal is before any database work.
func TestUnpauseReleaseTargetRequestValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*quartermasterpb.SetClusterReleaseTargetRequest)
		want   codes.Code
	}{
		// These would be valid on their own.
		"also a target": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Target = &quartermasterpb.ClusterReleaseTarget{ClusterId: "cluster-b", Channel: "stable", TargetVersion: "v2.0.0", RolloutPlanJson: "{}"}
		}, codes.InvalidArgument},
		"also conditional": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Conditional = &quartermasterpb.ConditionalClusterReleaseTarget{
				Target: &quartermasterpb.ClusterReleaseTarget{ClusterId: "cluster-b", Channel: "stable", TargetVersion: "v2.0.0", RolloutPlanJson: "{}"}}
		}, codes.InvalidArgument},
		"no cluster":       {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.ClusterId = "" }, codes.InvalidArgument},
		"no targets":       {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected = nil }, codes.InvalidArgument},
		"its own missing":  {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.ClusterId = "cluster-d" }, codes.InvalidArgument},
		"empty target":     {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[0] = nil }, codes.InvalidArgument},
		"target twice":     {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[0].ClusterId = "cluster-a" }, codes.InvalidArgument},
		"target by itself": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[1].ClusterId = "cluster-a" }, codes.InvalidArgument},
		"no time":          {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[0].UpdatedAt = nil }, codes.InvalidArgument},
		"invalid plan":     {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[0].RolloutPlanJson = "{" }, codes.InvalidArgument},
		"not paused":       {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[1].Paused = false }, codes.FailedPrecondition},
		"follows its channel": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			// No other cluster follows a channel, so these names are exact.
			r.Unpause.Expected[1].TargetVersion, r.Unpause.CheckedClusterIds = "", nil
		}, codes.FailedPrecondition},
		"unchecked cluster": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.CheckedClusterIds = nil }, codes.FailedPrecondition},
		"unchecked cluster that follows the channel": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.Expected[0].TargetVersion = ""
		}, codes.FailedPrecondition},
		"unchecked cluster with this version on another channel": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.Expected[0].Channel, r.Unpause.Expected[0].TargetVersion = "rc", "v2.0.0"
		}, codes.FailedPrecondition},
		"unchecked cluster that follows another channel": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.Expected[0].Channel, r.Unpause.Expected[0].TargetVersion = "rc", ""
		}, codes.FailedPrecondition},
		"another cluster checked": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.CheckedClusterIds = []string{"cluster-c"}
		}, codes.FailedPrecondition},
		"one more checked": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.CheckedClusterIds = []string{"cluster-a", "cluster-c"}
		}, codes.FailedPrecondition},
		"itself checked": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.CheckedClusterIds = []string{"cluster-a", "cluster-b"}
		}, codes.FailedPrecondition},
		"checked twice": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Unpause.CheckedClusterIds = []string{"cluster-a", "cluster-a"}
		}, codes.FailedPrecondition},
		"paused cluster checked": {func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Unpause.Expected[2].Paused = true }, codes.FailedPrecondition},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			req := unpauseRequest()
			tc.change(req)
			_, err := srv.SetClusterReleaseTarget(serviceCtx(), req)
			if status.Code(err) != tc.want || strings.Contains(err.Error(), "cluster target required") {
				t.Errorf("%v, want %v for this request", err, tc.want)
			}
			if strings.HasPrefix(name, "also ") && !strings.Contains(err.Error(), "set only one of") {
				t.Errorf("%v, want it to say that only one field can be set", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// All targets are locked and compared in order of their cluster ID, and then
// only the pause of one changes. A cluster pinned to another version needs no
// check.
func TestUnpauseReleaseTargetLocksEveryTarget(t *testing.T) {
	for _, changed := range []string{"", "cluster-a", "cluster-b", "cluster-c"} {
		t.Run("changed "+changed, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectBegin()
			expectLocks(mock, changed)
			if changed == "" {
				expectUnpause(mock).WillReturnRows(unpausedRow())
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			resp, err := srv.SetClusterReleaseTarget(serviceCtx(), unpauseRequest())
			if changed == "" {
				if err != nil || resp.GetTarget().GetClusterId() != "cluster-b" || resp.GetTarget().GetPaused() {
					t.Errorf("unpause = %v, %v", resp.GetTarget(), err)
				}
			} else if err = grpcutil.SanitizeError(err); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), targetChanged) {
				t.Errorf("%v, want FailedPrecondition: %s", err, targetChanged)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A deadlock is replayed as a whole. If a commit looks failed, the replay
// finds a changed target, so it reports neither success nor another unpause.
func TestUnpauseReleaseTargetReplay(t *testing.T) {
	for _, committed := range []bool{false, true} {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectBegin()
		if committed {
			expectLocks(mock, "")
			expectUnpause(mock).WillReturnRows(unpausedRow())
			mock.ExpectCommit().WillReturnError(&pq.Error{Code: "40001", Message: "lost after commit"})
			mock.ExpectBegin()
			expectLocks(mock, "cluster-b")
			mock.ExpectRollback()
		} else {
			mock.ExpectQuery(lockTarget).WillReturnError(&pq.Error{Code: "40P01", Message: "deadlock detected"})
			mock.ExpectRollback()
			mock.ExpectBegin()
			expectLocks(mock, "")
			expectUnpause(mock).WillReturnRows(unpausedRow())
			mock.ExpectCommit()
		}
		_, err := srv.SetClusterReleaseTarget(serviceCtx(), unpauseRequest())
		if committed != (status.Code(err) == codes.FailedPrecondition) || !committed && err != nil {
			t.Errorf("committed=%t: %v", committed, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
}

// The caller must be allowed to manage every cluster. An owner's clusters are
// locked first, in the same order, because other saves lock the cluster before
// its target.
func TestUnpauseReleaseTargetPermissions(t *testing.T) {
	owner := consentActor(conditionalTargetOwner, "owner", "owner")
	owns := func(mock sqlmock.Sqlmock, cluster string, owned bool) {
		mock.ExpectQuery(`SELECT EXISTS.*owner_tenant_id = \$2`).WithArgs(cluster, conditionalTargetOwner).
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(owned))
	}
	ownerLock := func(mock sqlmock.Sqlmock, cluster string, owned bool) {
		mock.ExpectQuery(`FOR SHARE`).WithArgs(cluster, conditionalTargetOwner).WillReturnRows(sqlmock.NewRows([]string{"owned"}).AddRow(owned))
	}
	unpause := func(mock sqlmock.Sqlmock) {
		expectLocks(mock, "")
		expectUnpause(mock).WillReturnRows(unpausedRow())
		mock.ExpectCommit()
	}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		expect func(sqlmock.Sqlmock)
		want   codes.Code
		text   string
	}{
		{"service", serviceCtx(), func(mock sqlmock.Sqlmock) { mock.ExpectBegin(); unpause(mock) }, codes.OK, ""},
		{"platform operator", context.WithValue(tenantCtx(conditionalTargetOwner, "member"), ctxkeys.KeyPlatformOperator, true),
			func(mock sqlmock.Sqlmock) { mock.ExpectBegin(); unpause(mock) }, codes.OK, ""},
		{"owner of every cluster", owner, func(mock sqlmock.Sqlmock) {
			for _, cluster := range []string{"cluster-a", "cluster-b", "cluster-c"} {
				owns(mock, cluster, true)
			}
			mock.ExpectBegin()
			for _, cluster := range []string{"cluster-a", "cluster-b", "cluster-c"} {
				ownerLock(mock, cluster, true)
			}
			unpause(mock)
		}, codes.OK, ""},
		{"owner of only some clusters", owner, func(mock sqlmock.Sqlmock) {
			owns(mock, "cluster-a", true)
			owns(mock, "cluster-b", true)
			owns(mock, "cluster-c", false)
		}, codes.PermissionDenied, "owner access required"},
		{"owner changed before the locks", owner, func(mock sqlmock.Sqlmock) {
			for _, cluster := range []string{"cluster-a", "cluster-b", "cluster-c"} {
				owns(mock, cluster, true)
			}
			mock.ExpectBegin()
			ownerLock(mock, "cluster-a", true)
			ownerLock(mock, "cluster-b", false)
			mock.ExpectRollback()
		}, codes.FailedPrecondition, "ownership changed"},
		{"viewer", consentActor(conditionalTargetOwner, "viewer", "viewer"), func(sqlmock.Sqlmock) {}, codes.PermissionDenied, ""},
		{"nobody", context.Background(), func(sqlmock.Sqlmock) {}, codes.Unauthenticated, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			tc.expect(mock)
			_, err := srv.SetClusterReleaseTarget(tc.ctx, unpauseRequest())
			if status.Code(err) != tc.want || !strings.Contains(status.Convert(err).Message(), tc.text) {
				t.Errorf("%v, want %v with %q", err, tc.want, tc.text)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestUnpauseReleaseTargetDatabaseFailure(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery(lockTarget).WillReturnError(errors.New("connection lost"))
	mock.ExpectRollback()
	if _, err := srv.SetClusterReleaseTarget(serviceCtx(), unpauseRequest()); status.Code(err) != codes.Internal {
		t.Errorf("%v, want Internal", err)
	}
}
