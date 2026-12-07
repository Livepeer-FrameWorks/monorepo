package grpc

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var updateProgressColumns = []string{
	"target_release", "phase", "deadline", "updated_at", "expected_components",
	"attempt_id", "attempt_includes_mist", "cluster_id", "row_version",
}

// A retry reopens only the named failed attempt at the named row version, of
// a node of the named cluster, and an attempt that may have included Mist only
// once Helmsman's own limit for it has passed. It saves the node idle with no
// target and the operator's note, so the reconciler starts the update again.
func TestRetryCommandReopensOnlyTheNamedFailedAttempt(t *testing.T) {
	service := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	longAgo := time.Now().Add(-time.Hour)
	recent := time.Now().Add(-time.Minute)
	request := &foghorncontrolpb.RetryNodeUpdateRequest{ClusterId: "cluster-1", NodeId: "node-1", AttemptId: "a1", RowVersion: 4, Note: "checked the edge"}
	row := func(phase string, deadline time.Time, attempt string, mist driver.Value, cluster string, version int64) *sqlmock.Rows {
		return sqlmock.NewRows(updateProgressColumns).
			AddRow("stable:v2", phase, deadline, time.Now(), `{"mist":"v2"}`, attempt, mist, cluster, version)
	}
	for name, tc := range map[string]struct {
		rows  *sqlmock.Rows
		saved int64
		want  codes.Code
	}{
		"the named failed attempt":        {row("failed", longAgo, "a1", true, "cluster-1", 4), 1, codes.OK},
		"a failed Helmsman-only attempt":  {row("failed", recent, "a1", false, "cluster-1", 4), 1, codes.OK},
		"another attempt":                 {row("failed", longAgo, "a2", true, "cluster-1", 4), 0, codes.Aborted},
		"another row version":             {row("failed", longAgo, "a1", true, "cluster-1", 5), 0, codes.Aborted},
		"an update still open":            {row("updating", longAgo, "a1", true, "cluster-1", 4), 0, codes.FailedPrecondition},
		"Mist that may still run":         {row("failed", recent, "a1", true, "cluster-1", 4), 0, codes.FailedPrecondition},
		"unknown Mist that may still run": {row("failed", recent, "a1", nil, "cluster-1", 4), 0, codes.FailedPrecondition},
		"a node of another cluster":       {row("failed", longAgo, "a1", true, "cluster-2", 4), 0, codes.NotFound},
		"changed after it was read":       {row("failed", longAgo, "a1", true, "cluster-1", 4), -1, codes.Aborted},
	} {
		t.Run(name, func(t *testing.T) {
			srv, mock := newLifecycleServer(t)
			mock.ExpectQuery(`name: GetNodeUpdateProgress`).WithArgs("node-1").WillReturnRows(tc.rows)
			switch tc.saved {
			case 1:
				mock.ExpectExec(`name: RetryFailedNodeUpdate`).
					WithArgs("checked the edge", "node-1", "a1", int64(4)).
					WillReturnResult(sqlmock.NewResult(0, 1))
			case -1:
				mock.ExpectExec(`name: RetryFailedNodeUpdate`).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			resp, err := srv.RetryNodeUpdate(service, request)
			if status.Code(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if tc.want == codes.OK && resp.GetRowVersion() != 5 {
				t.Fatalf("row version = %d, want 5", resp.GetRowVersion())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}

	srv, _ := newLifecycleServer(t)
	tenant := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, "tenant-a")
	if _, err := srv.RetryNodeUpdate(tenant, request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant retry err = %v, want PermissionDenied", err)
	}
	if _, err := srv.RetryNodeUpdate(service, &foghorncontrolpb.RetryNodeUpdateRequest{ClusterId: "cluster-1", NodeId: "node-1"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("retry without an attempt err = %v, want InvalidArgument", err)
	}
}
