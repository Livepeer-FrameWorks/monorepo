package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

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
	conditionalTargetOwner = "11111111-1111-4111-8111-111111111181"
	conditionalUpdate      = `UPDATE quartermaster\.cluster_release_targets SET[\s\S]*WHERE cluster_id = \$1 AND channel = \$6`
	conditionalCreate      = `INSERT INTO quartermaster\.cluster_release_targets[\s\S]*ON CONFLICT \(cluster_id\) DO NOTHING`
	conditionalReread      = `SELECT cluster_id, channel,[\s\S]*FROM quartermaster\.cluster_release_targets`
	targetChanged          = "target changed; read it again"
)

var conditionalTargetRead = time.Date(2026, 12, 1, 12, 0, 0, 123456000, time.UTC)

// conditionalRequest asks for v2.0.0 paused, from a read of v1.0.0 unpaused.
func conditionalRequest(create bool) *quartermasterpb.SetClusterReleaseTargetRequest {
	conditional := &quartermasterpb.ConditionalClusterReleaseTarget{
		Target: &quartermasterpb.ClusterReleaseTarget{ClusterId: "cluster-1", Channel: "stable", TargetVersion: "v2.0.0",
			RolloutPlanJson: `{"max_failed":1}`, Paused: true},
	}
	if !create {
		conditional.Expected = &quartermasterpb.ClusterReleaseTarget{ClusterId: "cluster-1", Channel: "stable", TargetVersion: "v1.0.0",
			// A float64 cannot hold this number, so the stored plan must be
			// compared as it was received.
			RolloutPlanJson: `{"batch_size": 12345678901234567890}`, UpdatedAt: timestamppb.New(conditionalTargetRead)}
	}
	return &quartermasterpb.SetClusterReleaseTargetRequest{Conditional: conditional}
}

func expectReleaseExists(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT EXISTS[\s\S]*edge_releases`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
}

// targetRow is a stored target. PostgreSQL prints its plan with a space.
func targetRow(version, plan string, paused bool) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"cluster_id", "channel", "target_version", "rollout_plan", "paused", "updated_at"}).
		AddRow("cluster-1", "stable", version, plan, paused, conditionalTargetRead.Add(time.Second))
}

// Exactly one field is set, and expected is a whole target of the same
// cluster. A refusal does no database work.
func TestConditionalReleaseTargetRequestValidation(t *testing.T) {
	for name, change := range map[string]func(*quartermasterpb.SetClusterReleaseTargetRequest){
		"both fields":   func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Target = r.Conditional.Target },
		"neither field": func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Conditional = nil },
		"no new target": func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Conditional.Target = nil },
		"another cluster": func(r *quartermasterpb.SetClusterReleaseTargetRequest) {
			r.Conditional.Expected.ClusterId = "cluster-2"
		},
		"no time":          func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Conditional.Expected.UpdatedAt = nil },
		"invalid time":     func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Conditional.Expected.UpdatedAt.Nanos = -1 },
		"invalid old plan": func(r *quartermasterpb.SetClusterReleaseTargetRequest) { r.Conditional.Expected.RolloutPlanJson = "{" },
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			req := conditionalRequest(false)
			change(req)
			_, err := srv.SetClusterReleaseTarget(serviceCtx(), req)
			if status.Code(err) != codes.InvalidArgument || name != "neither field" && strings.Contains(err.Error(), "cluster target required") {
				t.Errorf("%v, want InvalidArgument for this request", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestConditionalReleaseTargetSave(t *testing.T) {
	const wantPlan, oldPlan = `{"max_failed": 1}`, `{"batch_size": 12345678901234567890}`
	for _, tc := range []struct {
		name           string
		create, saved  bool
		stored         *sqlmock.Rows // read after nothing was saved; nil when there is none
		refusedChanged bool
	}{
		{"saves", false, true, nil, false},
		{"creates", true, true, nil, false},
		{"paused since the read", false, false, targetRow("v1.0.0", oldPlan, true), true},
		{"created since the read", true, false, targetRow("v1.0.0", oldPlan, false), true},
		{"removed since the read", false, false, nil, true},
		{"saved, then unpaused", false, false, targetRow("v2.0.0", wantPlan, false), true},
		{"saved, then given another plan", false, false, targetRow("v2.0.0", `{}`, true), true},
		{"already saved", false, false, targetRow("v2.0.0", wantPlan, true), false},
		{"already created", true, false, targetRow("v2.0.0", wantPlan, true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			expectReleaseExists(mock)
			var save *sqlmock.ExpectedQuery
			if tc.create {
				save = mock.ExpectQuery(conditionalCreate).WithArgs("cluster-1", "stable", "v2.0.0", `{"max_failed":1}`, true)
			} else {
				save = mock.ExpectQuery(conditionalUpdate).WithArgs("cluster-1", "stable", "v2.0.0", `{"max_failed":1}`, true,
					"stable", "v1.0.0", oldPlan, false, conditionalTargetRead)
			}
			if tc.saved {
				save.WillReturnRows(targetRow("v2.0.0", wantPlan, true))
			} else {
				save.WillReturnError(sql.ErrNoRows)
				reread := mock.ExpectQuery(conditionalReread).WithArgs("cluster-1")
				if tc.stored == nil {
					reread.WillReturnError(sql.ErrNoRows)
				} else {
					reread.WillReturnRows(tc.stored)
				}
			}
			resp, err := srv.SetClusterReleaseTarget(serviceCtx(), conditionalRequest(tc.create))
			if tc.refusedChanged {
				// Error sanitizing must keep the code and the text.
				err = grpcutil.SanitizeError(err)
				if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), targetChanged) {
					t.Errorf("%v, want FailedPrecondition: %s", err, targetChanged)
				}
			} else if err != nil || resp.GetTarget().GetTargetVersion() != "v2.0.0" || !resp.GetTarget().GetPaused() {
				t.Errorf("saved %v, %v; want v2.0.0 paused", resp.GetTarget(), err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The first attempt commits, but its reply is lost. The retry finds the target
// that it asked for, and does not undo a change made in between.
func TestConditionalReleaseTargetRetryAfterLostReply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored *sqlmock.Rows
		want   codes.Code
	}{
		{"unchanged", targetRow("v2.0.0", `{"max_failed": 1}`, true), codes.OK},
		{"unpaused in between", targetRow("v2.0.0", `{"max_failed": 1}`, false), codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			expectReleaseExists(mock)
			mock.ExpectQuery(conditionalUpdate).WillReturnError(&pq.Error{Code: "40001", Message: "lost after commit"})
			expectReleaseExists(mock)
			mock.ExpectQuery(conditionalUpdate).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(conditionalReread).WillReturnRows(tc.stored)
			if _, err := srv.SetClusterReleaseTarget(serviceCtx(), conditionalRequest(false)); status.Code(err) != tc.want {
				t.Errorf("retry = %v, want %v", err, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// An owner's save, and the read after a refused save, are in the transaction
// that holds the owner lock. Services, platform operators and providers need
// no lock, and nobody else reaches the target.
func TestConditionalReleaseTargetPermissions(t *testing.T) {
	owner := consentActor(conditionalTargetOwner, "owner", "owner")
	saved := func() *sqlmock.Rows { return targetRow("v2.0.0", `{"max_failed": 1}`, true) }
	save := func(mock sqlmock.Sqlmock) {
		expectReleaseExists(mock)
		mock.ExpectQuery(conditionalUpdate).WillReturnRows(saved())
	}
	ownerSave := func(owned bool, rest func(sqlmock.Sqlmock)) func(sqlmock.Sqlmock) {
		return func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT EXISTS.*owner_tenant_id = \$2`).WithArgs("cluster-1", conditionalTargetOwner).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			expectReleaseExists(mock)
			mock.ExpectBegin()
			mock.ExpectQuery(`FOR SHARE`).WithArgs("cluster-1", conditionalTargetOwner).
				WillReturnRows(sqlmock.NewRows([]string{"owned"}).AddRow(owned))
			rest(mock)
		}
	}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		expect func(sqlmock.Sqlmock)
		want   codes.Code
		text   string
	}{
		{"service", serviceCtx(), save, codes.OK, ""},
		{"platform operator", context.WithValue(tenantCtx(conditionalTargetOwner, "member"), ctxkeys.KeyPlatformOperator, true), save, codes.OK, ""},
		{"provider", tenantCtx(conditionalTargetOwner, "provider"), func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`is_provider`).WithArgs(conditionalTargetOwner).WillReturnRows(sqlmock.NewRows([]string{"is_provider"}).AddRow(true))
			save(mock)
		}, codes.OK, ""},
		{"owner", owner, ownerSave(true, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(conditionalUpdate).WillReturnRows(saved())
			mock.ExpectCommit()
		}), codes.OK, ""},
		{"owner after a change", owner, ownerSave(true, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(conditionalUpdate).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(conditionalReread).WillReturnRows(targetRow("v1.0.0", "{}", true))
			mock.ExpectRollback()
		}), codes.FailedPrecondition, targetChanged},
		{"owner changed before the save", owner, ownerSave(false, func(mock sqlmock.Sqlmock) {
			mock.ExpectRollback()
		}), codes.FailedPrecondition, "ownership changed"},
		{"another tenant", owner, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT EXISTS.*owner_tenant_id = \$2`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		}, codes.PermissionDenied, "owner access required"},
		{"viewer", consentActor(conditionalTargetOwner, "viewer", "viewer"), func(sqlmock.Sqlmock) {}, codes.PermissionDenied, ""},
		{"nobody", context.Background(), func(sqlmock.Sqlmock) {}, codes.Unauthenticated, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			tc.expect(mock)
			_, err := srv.SetClusterReleaseTarget(tc.ctx, conditionalRequest(false))
			if status.Code(err) != tc.want || !strings.Contains(status.Convert(err).Message(), tc.text) {
				t.Errorf("%v, want %v with %q", err, tc.want, tc.text)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Neither failure is reported as a changed target.
func TestConditionalReleaseTargetDatabaseFailure(t *testing.T) {
	for _, rereadFails := range []bool{false, true} {
		srv, _, mock := newMockQuartermasterServer(t)
		expectReleaseExists(mock)
		if rereadFails {
			mock.ExpectQuery(conditionalUpdate).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(conditionalReread).WillReturnError(errors.New("connection lost"))
		} else {
			mock.ExpectQuery(conditionalUpdate).WillReturnError(errors.New("connection lost"))
		}
		if _, err := srv.SetClusterReleaseTarget(serviceCtx(), conditionalRequest(false)); status.Code(err) != codes.Internal {
			t.Errorf("reread fails=%t: %v, want Internal", rereadFails, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
}
