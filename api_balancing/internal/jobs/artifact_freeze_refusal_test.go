package jobs

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// textContaining matches a string argument holding every part.
type textContaining []string

func (m textContaining) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	for _, part := range m {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}

const deferFreezeSQL = "UPDATE foghorn.artifacts.*sync_status = 'failed'.*sync_error.*last_sync_attempt = NOW\\(\\).*failure_count = failure_count \\+ 1.*sync_status IN \\('pending', 'failed'\\)"

// A freeze the contract refuses is recorded on the artifact as a failed attempt carrying the refusal. The
// pending and failed lists are ordered by age and capped at the batch size, so a refused artifact the pass
// leaves untouched is listed first again on every pass: enough of them fill the batch and newer artifacts
// never freeze. The recorded attempt puts it behind them under the failed-retry backoff.
func TestFreezePass_RecordsARefusedFreezeAsABackedOffAttempt(t *testing.T) {
	for _, failed := range []bool{false, true} {
		mockDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		rows := sqlmock.NewRows(freezeRowColumns()).
			AddRow("clip-old", "clip", "stream1", "tenant1", "mkv", "{node-eu}", "{/data/clip-old.mkv}", "platform-eu", "", "")
		fc := &freezeCapture{}
		r := newTestReconciler(t, mockDB, &mockReconcilerS3Client{}, nil, fc.send)
		r.nodeCluster = clustersOf(map[string]string{"node-eu": "platform-eu"})
		r.prepareFreeze = func(context.Context, string, string, string, string, string, string, string, time.Duration) (control.FreezeAssignment, string, bool) {
			return control.FreezeAssignment{}, "origin_storage_remote", false
		}
		if failed {
			mock.ExpectQuery("SELECT.*FROM foghorn.artifacts.*sync_status = 'failed'").WillReturnRows(rows)
		} else {
			mock.ExpectQuery("SELECT a.artifact_hash").WillReturnRows(rows)
		}
		mock.ExpectExec(deferFreezeSQL).
			WithArgs(textContaining{"origin_storage_remote"}, "clip-old", "tenant1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		if failed {
			r.retryFailed(context.Background())
		} else {
			r.advancePending(context.Background())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("failed=%v: refused freeze not recorded on the artifact: %v", failed, err)
		}
		if fc.count() != 0 {
			t.Fatalf("failed=%v: sent %d freezes for a refused assignment", failed, fc.count())
		}
		mockDB.Close()
	}
}

// A clip or VOD whose every complete copy is on a known node of another cluster than its origin cannot be
// frozen from any of them (authorizeStorageReplication admits only origin-cluster nodes), and unlike a
// chapter it has no stored source to be produced again from. The pass does not ask for the freeze the
// contract refuses; it records the reason, naming the origin and the nodes, on the artifact.
func TestFreezePass_RecordsAClipWithEveryCopyOutsideItsOrigin(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	mock.ExpectQuery("SELECT a.artifact_hash").
		WillReturnRows(sqlmock.NewRows(freezeRowColumns()).
			AddRow("clip-away", "clip", "stream1", "tenant1", "mkv", "{byoc-node}", "{/data/clip-away.mkv}", "platform-eu", "", ""))
	mock.ExpectExec(deferFreezeSQL).
		WithArgs(textContaining{"outside origin cluster platform-eu", "byoc-node"}, "clip-away", "tenant1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	fc := &freezeCapture{}
	r := newTestReconciler(t, mockDB, &mockReconcilerS3Client{}, nil, fc.send)
	r.nodeCluster = clustersOf(map[string]string{"byoc-node": "byoc-cluster"})
	r.prepareFreeze = func(_ context.Context, _, _, _, _, _, _, nodeID string, _ time.Duration) (control.FreezeAssignment, string, bool) {
		t.Fatalf("asked for a freeze from %s, a node outside the origin cluster", nodeID)
		return control.FreezeAssignment{}, "", false
	}

	r.advancePending(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A refused freeze is logged as a warning an operator sees, once per artifact and reason: a chapter that
// never reached storage for two days was refused on every pass at Debug. The next pass refusing the same
// artifact for the same reason does not warn again.
func TestFreezePass_WarnsOnceForARepeatedRefusal(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()
	logger, hook := logrustest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	fc := &freezeCapture{}
	r := newTestReconciler(t, mockDB, &mockReconcilerS3Client{}, nil, fc.send)
	r.logger = logger
	r.nodeCluster = clustersOf(map[string]string{"node-eu": "platform-eu"})
	r.prepareFreeze = func(context.Context, string, string, string, string, string, string, string, time.Duration) (control.FreezeAssignment, string, bool) {
		return control.FreezeAssignment{}, "cluster_not_authorized", false
	}
	mock.MatchExpectationsInOrder(false)
	for range 2 {
		mock.ExpectQuery("SELECT a.artifact_hash").
			WillReturnRows(sqlmock.NewRows(freezeRowColumns()).
				AddRow("chapter-pb", "vod", "", "tenant1", "mkv", "{node-eu}", "{/data/chapter-pb.mkv}", "platform-eu", "", ""))
		mock.ExpectExec("UPDATE foghorn.artifacts").WillReturnResult(sqlmock.NewResult(0, 1))
	}

	r.advancePending(context.Background())
	r.advancePending(context.Background())

	var warned []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Level <= logrus.WarnLevel && entry.Data["artifact_hash"] == "chapter-pb" {
			warned = append(warned, entry)
		}
	}
	if len(warned) != 1 || warned[0].Data["reason"] != "cluster_not_authorized" {
		t.Fatalf("two refused passes logged %d warnings for the artifact, want one naming the reason: %v", len(warned), warned)
	}
}
