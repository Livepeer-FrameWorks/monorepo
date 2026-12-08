package orchestrator

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	qmcli "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc"
)

// ===========================================================================
// QM ClusterService fake — drives ReconcileReleaseTargets/reconcileTarget.
//
// Both RPCs the reconciler calls (ListClusterReleaseTargets, ListEdgeReleases)
// live on quartermaster's ClusterService. We stand up a localhost gRPC server
// hosting a settable double and dial it with a REAL qmclient.GRPCClient, which
// is what ReconcileReleaseTargets accepts. This is the Commodore-fake pattern
// applied to the Quartermaster concrete client.
// ===========================================================================

type clusterReleaseFakeOrch struct {
	quartermasterpb.UnimplementedClusterServiceServer

	listTargets  func(context.Context, *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error)
	listReleases func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error)
}

func (f *clusterReleaseFakeOrch) ListClusterReleaseTargets(ctx context.Context, req *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
	if f.listTargets != nil {
		return f.listTargets(ctx, req)
	}
	return &quartermasterpb.ListClusterReleaseTargetsResponse{}, nil
}

func (f *clusterReleaseFakeOrch) ListEdgeReleases(ctx context.Context, req *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
	if f.listReleases != nil {
		return f.listReleases(ctx, req)
	}
	return &quartermasterpb.ListEdgeReleasesResponse{}, nil
}

// startQMFakeOrch serves the fake on a localhost listener and returns a real
// qmclient.GRPCClient pointed at it. All resources are torn down on cleanup.
func startQMFakeOrch(t *testing.T, fake *clusterReleaseFakeOrch) *qmcli.GRPCClient {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	quartermasterpb.RegisterClusterServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()

	client, err := qmcli.NewGRPCClient(qmcli.GRPCConfig{
		GRPCAddr:      lis.Addr().String(),
		AllowInsecure: true,
		Logger:        logging.NewLogger(),
		Timeout:       5 * time.Second,
	})
	if err != nil {
		srv.Stop()
		_ = lis.Close()
		t.Fatalf("qm client: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		srv.Stop()
		_ = lis.Close()
	})
	return client
}

// installMockDBOrch swaps control's package-level *sql.DB for a sqlmock and
// restores the prior DB on cleanup. Unique helper for this assignment.
func installMockDBOrch(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	prev := control.GetDB()
	control.SetDB(mockDB)
	t.Cleanup(func() {
		control.SetDB(prev)
		mockDB.Close()
	})
	return mock
}

// seedNativeNodeOrch registers a healthy, native, normal-mode node in the
// default state manager so eligibleNodes/nodesInCluster will return it. The
// state manager is reset by the caller via state.ResetDefaultManagerForTests().
func seedNativeNodeOrch(sm *state.StreamStateManager, nodeID, clusterID string) {
	sm.TouchNode(nodeID, true)
	sm.SetNodeRuntimeInfo(nodeID, "native", "linux", "amd64", "cpu")
	sm.SetNodeConnectionInfo(context.Background(), nodeID, "", "", clusterID, nil)
}

// ===========================================================================
// ReconcileReleaseTargets — top-level fan-out + error joining
// ===========================================================================

// A QM list error propagates out of ReconcileReleaseTargets unchanged. This is
// the fail-fast arm before any per-target work.
func TestReconcileReleaseTargets_ListErrorPropagatesOrch(t *testing.T) {
	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listTargets: func(context.Context, *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
			return nil, context.DeadlineExceeded
		},
	})
	if err := ReconcileReleaseTargets(context.Background(), qm); err == nil {
		t.Fatal("ReconcileReleaseTargets returned nil for a QM list error")
	}
}

// A paused target is skipped without invoking ListEdgeReleases — the rollout
// must never advance a cluster an operator has explicitly paused. (Note: a
// repeated proto message field cannot carry a nil entry over the wire — gRPC
// materializes it as an empty message — so the `target == nil` guard in the
// loop is only reachable in-process and is not asserted here.)
func TestReconcileReleaseTargets_SkipsPausedTargetOrch(t *testing.T) {
	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listTargets: func(context.Context, *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
			return &quartermasterpb.ListClusterReleaseTargetsResponse{
				Targets: []*quartermasterpb.ClusterReleaseTarget{
					{ClusterId: "cluster-paused", Paused: true, TargetVersion: "v1"},
				},
			}, nil
		},
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			t.Error("ListEdgeReleases called for a paused target")
			return &quartermasterpb.ListEdgeReleasesResponse{}, nil
		},
	})
	if err := ReconcileReleaseTargets(context.Background(), qm); err != nil {
		t.Fatalf("ReconcileReleaseTargets: %v", err)
	}
}

// reconcileTarget errors are joined and surfaced wrapped with the cluster id.
// We force an error by returning an invalid rollout plan for a live target.
func TestReconcileReleaseTargets_JoinsTargetErrorsOrch(t *testing.T) {
	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listTargets: func(context.Context, *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
			return &quartermasterpb.ListClusterReleaseTargetsResponse{
				Targets: []*quartermasterpb.ClusterReleaseTarget{
					{ClusterId: "cluster-bad", TargetVersion: "v1", RolloutPlanJson: `{"capacity_floor":2}`},
				},
			}, nil
		},
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{
				Releases: []*quartermasterpb.EdgeRelease{
					{Channel: "stable", Version: "v1", ComponentsJson: "{}"},
				},
			}, nil
		},
	})
	err := ReconcileReleaseTargets(context.Background(), qm)
	if err == nil {
		t.Fatal("ReconcileReleaseTargets swallowed a per-target error")
	}
	if !strings.Contains(err.Error(), "cluster-bad") {
		t.Fatalf("joined error %q does not name the failing cluster", err.Error())
	}
}

// ===========================================================================
// reconcileTarget — early-exit decision arms
// ===========================================================================

// No releases for the target channel/version is a no-op (returns nil, no
// snapshot/budget work). Locks the "nothing published yet" arm.
func TestReconcileTarget_NoReleasesIsNoopOrch(t *testing.T) {
	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{}, nil
		},
	})
	err := reconcileTarget(context.Background(), qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId:     "cluster-a",
		Channel:       "stable",
		TargetVersion: "v1.2.3",
	})
	if err != nil {
		t.Fatalf("reconcileTarget with no releases = %v, want nil", err)
	}
}

// An invalid rollout_plan_json fails parsing inside reconcileTarget and the
// error propagates. Guards the plan-validation gate on the live path.
func TestReconcileTarget_InvalidPlanPropagatesOrch(t *testing.T) {
	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{
				Releases: []*quartermasterpb.EdgeRelease{
					{Channel: "stable", Version: "v1.2.3", ComponentsJson: "{}"},
				},
			}, nil
		},
	})
	err := reconcileTarget(context.Background(), qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId:       "cluster-a",
		Channel:         "stable",
		TargetVersion:   "v1.2.3",
		RolloutPlanJson: `{"capacity_floor_percent":80}`, // unsupported -> parse error
	})
	if err == nil {
		t.Fatal("reconcileTarget accepted an unsupported rollout plan")
	}
}

// Malformed components_json fails parseReleaseComponents and propagates. This
// is reached only after rolloutFailed returns false (the default plan has no
// abort threshold), so it also exercises that gate's false arm.
func TestReconcileTarget_MalformedComponentsPropagatesOrch(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil) // rolloutFailed/budget DB helpers tolerate nil DB
	t.Cleanup(func() { control.SetDB(prevDB) })

	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{
				Releases: []*quartermasterpb.EdgeRelease{
					{Channel: "stable", Version: "v1.2.3", ComponentsJson: "{not json"},
				},
			}, nil
		},
	})
	err := reconcileTarget(context.Background(), qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId:     "cluster-a",
		Channel:       "stable",
		TargetVersion: "v1.2.3",
	})
	if err == nil {
		t.Fatal("reconcileTarget accepted malformed components_json")
	}
}

// With valid components but ZERO eligible nodes in the cluster, reconcileTarget
// returns nil before touching the DB. Proves the empty-cluster short-circuit
// (len(nodes)==0) gates the rollout, never the budget loop.
func TestReconcileTarget_NoEligibleNodesIsNoopOrch(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	prevDB := control.GetDB()
	control.SetDB(nil)
	t.Cleanup(func() {
		control.SetDB(prevDB)
		state.ResetDefaultManagerForTests()
	})
	// A legacy multi-container docker node in the target cluster is present
	// but NOT eligible (native and single-image container nodes are).
	sm.TouchNode("docker-node", true)
	sm.SetNodeRuntimeInfo("docker-node", "docker", "linux", "amd64", "cpu")
	sm.SetNodeConnectionInfo(context.Background(), "docker-node", "", "", "cluster-a", nil)

	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{
				Releases: []*quartermasterpb.EdgeRelease{
					{Channel: "stable", Version: "v1.2.3", ComponentsJson: `{"helmsman":{"version":"v0.4.5","artifact_url":"https://e/h.tgz","checksum":"sha256:bb"}}`},
				},
			}, nil
		},
	})
	err := reconcileTarget(context.Background(), qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId:     "cluster-a",
		Channel:       "stable",
		TargetVersion: "v1.2.3",
	})
	if err != nil {
		t.Fatalf("reconcileTarget with no eligible nodes = %v, want nil", err)
	}
}

// Full happy path: one eligible native node, idle progress, budget=1. The
// reconciler loads progress (idle), reconcileWarmups is a no-op, budget allows
// one update, currentNodeComponents reports the node lacks the desired version,
// and applyReleaseUpdate routes the non-Mist (helmsman) component through the
// DIRECT path — which persists `updating` then attempts a control-stream push.
// With no control stream connected that push fails with ErrNotConnected, which
// reconcileTarget surfaces. This locks the cordon->...->apply SEQUENCING for a
// fresh node under available budget.
func TestReconcileTarget_FreshNodeDrivesDirectUpdateOrch(t *testing.T) {
	savedAt := time.Now()
	sm := state.ResetDefaultManagerForTests()
	control.Init(logging.NewLogger(), nil, nil) // no live control stream
	mock := installMockDBOrch(t)
	// This replica held the node's connection when it decided; the connection
	// is gone by the send.
	prevHere := nodeConnectedHere
	nodeConnectedHere = func(string) bool { return true }
	t.Cleanup(func() {
		nodeConnectedHere = prevHere
		state.ResetDefaultManagerForTests()
		control.Init(logging.NewLogger(), nil, nil)
	})
	seedNativeNodeOrch(sm, "edge-1", "cluster-a")

	// Call order inside reconcileTarget for a single idle node under default
	// (non-canary) plan: reconcileWarmups->loadProgress, rolloutBudget->
	// activeUpdateCount, budget-loop->loadProgress, currentNodeComponents,
	// applyReleaseUpdate->ApplyDirectUpdate->loadProgress, then two writes.
	// Distinct SQL regexes keep the count and loadProgress rows from being
	// mismatched by ordered sqlmock.
	loadProgressQ := `COALESCE\(target_release`

	// reconcileWarmups loadProgress -> idle (not warming).
	mock.ExpectQuery(loadProgressQ).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows(loadProgressColumns()).
			AddRow("", "idle", nil, savedAt, "{}", "", nil, "", 0))
	// rolloutBudget: activeUpdateCount counts the cluster's open updates -> none.
	mock.ExpectQuery(`name: CountOpenNodeUpdatesInCluster`).
		WillReturnRows(sqlmock.NewRows([]string{"open_updates"}).AddRow(0))
	// Budget loop: loadProgress -> idle (same node).
	mock.ExpectQuery(loadProgressQ).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows(loadProgressColumns()).
			AddRow("", "idle", nil, savedAt, "{}", "", nil, "", 0))
	// currentNodeComponents: node has no helmsman version yet.
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows([]string{"component", "current_version"}))
	// ApplyDirectUpdate loadProgress -> idle (fresh, so it persists `updating`).
	mock.ExpectQuery(loadProgressQ).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows(loadProgressColumns()).
			AddRow("", "idle", nil, savedAt, "{}", "", nil, "", 0))
	// No live replica is below the update feature level.
	mock.ExpectQuery(`name: CountLiveReplicasBelowUpdateFeatureLevel`).
		WillReturnRows(sqlmock.NewRows([]string{"below"}).AddRow(0))
	// The start is saved only over that state, then its failure only over the
	// start once the control push fails.
	mock.ExpectExec(`UPDATE foghorn\.node_update_state`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE foghorn\.node_update_state`).
		WithArgs("stable:v1.2.3", "failed", sqlmock.AnyArg(), sqlmock.AnyArg(), nil,
			"edge-1", "stable:v1.2.3", "updating", `{"helmsman":"v0.4.5"}`, nil, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	qm := startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			return &quartermasterpb.ListEdgeReleasesResponse{
				Releases: []*quartermasterpb.EdgeRelease{
					{Channel: "stable", Version: "v1.2.3", ComponentsJson: `{"helmsman":{"version":"v0.4.5","artifacts":{"linux/amd64":{"artifact_url":"https://e/h.tgz","checksum":"sha256:bb"}}}}`},
				},
			}, nil
		},
	})
	err := reconcileTarget(context.Background(), qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId:       "cluster-a",
		Channel:         "stable",
		TargetVersion:   "v1.2.3",
		RolloutPlanJson: `{"batch_size":1}`,
	})
	if err == nil {
		t.Fatal("expected control-stream ErrNotConnected to surface from the apply path")
	}
	if !errors.Is(err, control.ErrNotConnected) {
		t.Fatalf("reconcileTarget error = %v, want control.ErrNotConnected", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

// ===========================================================================
// DB-backed decision helpers — exact tenant/phase predicate semantics
// ===========================================================================

// activeUpdateCount returns its safe zero when the DB is unavailable — the
// rollout must not crash without a DB.
func TestActiveUpdateCount_NilDBIsZeroOrch(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil)
	t.Cleanup(func() { control.SetDB(prevDB) })

	nodes := []*state.NodeState{{NodeID: "a"}, {NodeID: "b"}}
	if got := activeUpdateCount(context.Background(), "cluster-a", nodes); got != 0 {
		t.Errorf("activeUpdateCount with nil DB = %d, want 0", got)
	}
}

// activeUpdateCount asks for the cluster's open updates, also of the nodes in
// memory, and a read that fails counts every node in memory, so no more
// updates start.
func TestActiveUpdateCount_CountsNonTerminalOrch(t *testing.T) {
	mock := installMockDBOrch(t)
	q := `name: CountOpenNodeUpdatesInCluster`
	mock.ExpectQuery(q).WithArgs("cluster-a", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"open_updates"}).AddRow(1))
	mock.ExpectQuery(q).WillReturnError(sql.ErrConnDone)

	nodes := []*state.NodeState{{NodeID: "busy"}, {NodeID: "free"}}
	if got := activeUpdateCount(context.Background(), "cluster-a", nodes); got != 1 {
		t.Fatalf("activeUpdateCount = %d, want 1", got)
	}
	if got := activeUpdateCount(context.Background(), "cluster-a", nodes); got != 2 {
		t.Fatalf("activeUpdateCount after a failed read = %d, want every node", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// failedTargetCount filters on BOTH node_id AND target_release (tenant/target
// isolation): only the matching node that is in phase `failed` counts. A node
// failed against a DIFFERENT target_release does not match the WHERE clause.
func TestFailedTargetCount_FiltersByTargetReleaseOrch(t *testing.T) {
	mock := installMockDBOrch(t)
	q := `WHERE node_id = \$1 AND target_release = \$2`

	mock.ExpectQuery(q).WithArgs("n1", "stable:v2").
		WillReturnRows(sqlmock.NewRows([]string{"phase"}).AddRow("failed"))
	mock.ExpectQuery(q).WithArgs("n2", "stable:v2").
		WillReturnError(sql.ErrNoRows) // no row for THIS target -> not failed

	nodes := []*state.NodeState{{NodeID: "n1"}, {NodeID: "n2"}}
	if got := failedTargetCount(context.Background(), nodes, "stable:v2"); got != 1 {
		t.Fatalf("failedTargetCount = %d, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// completedTargetCount counts only phase==idle rows for the matching target,
// also asserting the (node_id, target_release) predicate is bound.
func TestCompletedTargetCount_CountsIdleForTargetOrch(t *testing.T) {
	mock := installMockDBOrch(t)
	q := `WHERE node_id = \$1 AND target_release = \$2`

	mock.ExpectQuery(q).WithArgs("done", "stable:v2").
		WillReturnRows(sqlmock.NewRows([]string{"phase"}).AddRow("idle"))
	mock.ExpectQuery(q).WithArgs("mid", "stable:v2").
		WillReturnRows(sqlmock.NewRows([]string{"phase"}).AddRow("draining"))

	nodes := []*state.NodeState{{NodeID: "done"}, {NodeID: "mid"}}
	if got := completedTargetCount(context.Background(), nodes, "stable:v2"); got != 1 {
		t.Fatalf("completedTargetCount = %d, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// failedTargetCount and completedTargetCount both return 0 with a nil DB rather
// than panicking — the abort/canary math must degrade safely.
func TestTargetCounts_NilDBAreZeroOrch(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil)
	t.Cleanup(func() { control.SetDB(prevDB) })

	nodes := []*state.NodeState{{NodeID: "a"}}
	if got := failedTargetCount(context.Background(), nodes, "rel"); got != 0 {
		t.Errorf("failedTargetCount nil DB = %d, want 0", got)
	}
	if got := completedTargetCount(context.Background(), nodes, "rel"); got != 0 {
		t.Errorf("completedTargetCount nil DB = %d, want 0", got)
	}
}

// rolloutFailed returns false immediately (no DB read) when the plan has no
// abort threshold (ErrorAbort=false AND MaxFailed<=0). Locks the "abort
// disabled" gate that precedes any failedTargetCount query.
func TestRolloutFailed_DisabledWhenNoThresholdOrch(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil)
	t.Cleanup(func() { control.SetDB(prevDB) })

	if rolloutFailed(context.Background(), "cluster-a", "stable:v2", rolloutPlan{}) {
		t.Fatal("rolloutFailed = true with no abort threshold configured")
	}
}

// rolloutFailed trips when failed nodes in the cluster reach MaxFailed. We seed
// one native node into the cluster snapshot and back its failed phase via
// sqlmock; with MaxFailed=1 the rollout must report failed (true).
func TestRolloutFailed_TripsAtMaxFailedOrch(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	mock := installMockDBOrch(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	seedNativeNodeOrch(sm, "edge-x", "cluster-a")

	mock.ExpectQuery(`WHERE node_id = \$1 AND target_release = \$2`).
		WithArgs("edge-x", "stable:v2").
		WillReturnRows(sqlmock.NewRows([]string{"phase"}).AddRow("failed"))

	if !rolloutFailed(context.Background(), "cluster-a", "stable:v2", rolloutPlan{MaxFailed: 1}) {
		t.Fatal("rolloutFailed = false; want true when failed count meets MaxFailed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// currentNodeComponents maps component->current_version filtered by node_id,
// and returns an error (not a partial map) when the DB query itself fails.
func TestCurrentNodeComponents_MapsRowsAndErrorsOrch(t *testing.T) {
	mock := installMockDBOrch(t)

	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows([]string{"component", "current_version"}).
			AddRow("mist", "v1.2.3").
			AddRow("helmsman", "v0.4.5"))

	got, err := currentNodeComponents(context.Background(), "edge-1")
	if err != nil {
		t.Fatalf("currentNodeComponents: %v", err)
	}
	if got["mist"] != "v1.2.3" || got["helmsman"] != "v0.4.5" {
		t.Fatalf("component map = %v, want mist/helmsman versions", got)
	}

	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WithArgs("edge-2").
		WillReturnError(context.DeadlineExceeded)
	if _, err := currentNodeComponents(context.Background(), "edge-2"); err == nil {
		t.Fatal("currentNodeComponents swallowed a query error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// currentNodeComponents returns an error (component-version DB unavailable) when
// control has no DB, so the reconciler aborts rather than treating a node as
// already up to date.
func TestCurrentNodeComponents_NilDBErrorsOrch(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil)
	t.Cleanup(func() { control.SetDB(prevDB) })

	if _, err := currentNodeComponents(context.Background(), "edge-1"); err == nil {
		t.Fatal("currentNodeComponents with nil DB returned nil error")
	}
}

// rolloutDBOrch is an in-memory node_update_state and node_components, so a
// test can run several reconcile passes whatever queries each pass makes.
type rolloutDBOrch struct {
	mu         sync.Mutex
	progress   map[string]rolloutRowOrch
	components map[string]map[string]string
	updated    map[string]time.Time // by node, when its update state was last saved
	saves      int
	beforeSave func()             // runs once, before the next conditional save
	failSave   func(func()) error // replaces a conditional save, which it is given
	// afterProgressRead runs after every read of an update state, outside the lock.
	afterProgressRead func()
	// mistSends is node_mist_sends: the attempt ID by "node package".
	mistSends map[string]string
	// mistRetries are the retry columns of node_mist_sends by "node package".
	mistRetries map[string]*mistRetryOrch
	// results is node_update_results in save order; failRecord fails each save.
	results    []savedResultOrch
	failRecord error
	// olderReplicas is how many live replicas are below the update feature level.
	olderReplicas int64
}

// mistRetryOrch is what node_mist_sends keeps for a retry: the target of the
// last send, the failures that changed nothing at it, and the retry time.
type mistRetryOrch struct {
	target, attemptID string
	unchanged         int
	next              *time.Time
}

type savedResultOrch struct {
	nodeID, deliveryID, attemptID, outcome string
}

type rolloutRowOrch struct {
	target, phase, lastError, expected string
	deadline                           driver.Value
	// The saved attempt: its ID, whether it included Mist (nil when unknown)
	// and its cluster. rowVersion is raised by every conditional save.
	attemptID, clusterID string
	includesMist         driver.Value
	rowVersion           int64
}

// progressValues is the row as GetNodeUpdateProgress returns it.
func (row rolloutRowOrch) progressValues(updated time.Time) []driver.Value {
	expected := row.expected
	if expected == "" {
		expected = "{}"
	}
	return []driver.Value{row.target, row.phase, row.deadline, updated, expected, row.attemptID, row.includesMist, row.clusterID, row.rowVersion}
}

func (d *rolloutDBOrch) Connect(context.Context) (driver.Conn, error) {
	return rolloutConnOrch{d}, nil
}
func (d *rolloutDBOrch) Driver() driver.Driver { return nil }

func (d *rolloutDBOrch) row(nodeID string) rolloutRowOrch {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.progress[nodeID]
}

func (d *rolloutDBOrch) setRow(nodeID string, row rolloutRowOrch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	row.deadline = storedTime(row.deadline)
	d.progress[nodeID] = row
}

// storedTime is a time as PostgreSQL keeps it, in microseconds: time.Now()
// has nanoseconds on Linux, and a value read back never does.
func storedTime(v driver.Value) driver.Value {
	if at, ok := v.(time.Time); ok && at.Nanosecond()%1000 != 0 {
		return at.Truncate(time.Microsecond)
	}
	return v
}

func (d *rolloutDBOrch) report(nodeID, component, version string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.components[nodeID] == nil {
		d.components[nodeID] = map[string]string{}
	}
	d.components[nodeID][component] = version
}

type rolloutConnOrch struct{ db *rolloutDBOrch }

func (rolloutConnOrch) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (rolloutConnOrch) Close() error                        { return nil }

// Begin starts a transaction whose statements apply at once; nothing here
// fails inside one, so there is nothing to roll back.
func (rolloutConnOrch) Begin() (driver.Tx, error) { return rolloutTxOrch{}, nil }

type rolloutTxOrch struct{}

func (rolloutTxOrch) Commit() error   { return nil }
func (rolloutTxOrch) Rollback() error { return nil }

func (c rolloutConnOrch) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.query(ctx, query, args)
	if hook := c.db.afterProgressRead; hook != nil && (strings.Contains(query, "name: GetNodeUpdateProgress ") || strings.Contains(query, "name: ListOpenNodeUpdates ")) {
		hook()
	}
	return rows, err
}

// openUpdates answers ListOpenNodeUpdates: every row of a sent update, in
// node order. The caller holds the lock.
func (d *rolloutDBOrch) openUpdates() driver.Rows {
	rows := &rolloutRowsOrch{columns: append([]string{"node_id"}, loadProgressColumns()...)}
	nodes := make([]string, 0, len(d.progress))
	for nodeID := range d.progress {
		nodes = append(nodes, nodeID)
	}
	sort.Strings(nodes)
	for _, nodeID := range nodes {
		row := d.progress[nodeID]
		if !slices.Contains([]string{"updating", "updating_restore", "warming", "warming_restore"}, row.phase) {
			continue
		}
		updated, saved := d.updated[nodeID]
		if !saved {
			updated = time.Now().Truncate(time.Microsecond)
			if d.updated == nil {
				d.updated = map[string]time.Time{}
			}
			d.updated[nodeID] = updated
		}
		rows.values = append(rows.values, append([]driver.Value{nodeID}, row.progressValues(updated)...))
	}
	return rows
}

// saveRow stores row as a save by another replica does, with a new updated_at.
func (d *rolloutDBOrch) saveRow(nodeID string, row rolloutRowOrch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	row.deadline = storedTime(row.deadline)
	d.progress[nodeID] = row
	if d.updated == nil {
		d.updated = map[string]time.Time{}
	}
	d.saves++
	d.updated[nodeID] = time.Unix(int64(d.saves), 0)
}

func (c rolloutConnOrch) query(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	if strings.Contains(query, "name: ListOpenNodeUpdates ") {
		return c.db.openUpdates(), nil
	}
	if strings.Contains(query, "name: CountLiveReplicasBelowUpdateFeatureLevel ") {
		return &rolloutRowsOrch{columns: []string{"below"}, values: [][]driver.Value{{c.db.olderReplicas}}}, nil
	}
	if strings.Contains(query, "name: NodeMistRetryDue ") {
		nodeID, _ := args[0].Value.(string)
		attemptID, _ := args[1].Value.(string)
		due := false
		for key, retry := range c.db.mistRetries {
			if strings.HasPrefix(key, nodeID+" ") && retry.attemptID == attemptID && retry.unchanged >= 1 && retry.unchanged <= 4 &&
				retry.next != nil && !retry.next.After(time.Now()) {
				due = true
			}
		}
		return &rolloutRowsOrch{columns: []string{"due"}, values: [][]driver.Value{{due}}}, nil
	}
	if strings.Contains(query, "name: CountOpenNodeUpdatesInCluster ") {
		clusterID, _ := args[0].Value.(string)
		// The node IDs arrive as a PostgreSQL array literal.
		tracked, _ := args[1].Value.(string)
		var open int64
		for nodeID, row := range c.db.progress {
			if row.phase == "" || row.phase == "idle" || row.phase == "failed" {
				continue
			}
			if row.clusterID == clusterID || (row.clusterID == "" && strings.Contains(tracked, `"`+nodeID+`"`)) {
				open++
			}
		}
		return &rolloutRowsOrch{columns: []string{"open_updates"}, values: [][]driver.Value{{open}}}, nil
	}
	nodeID, _ := args[0].Value.(string)
	row, found := c.db.progress[nodeID]
	switch {
	case strings.Contains(query, "name: GetNodeUpdateProgress "):
		rows := &rolloutRowsOrch{columns: loadProgressColumns()}
		if found {
			updated, saved := c.db.updated[nodeID]
			if !saved {
				updated = time.Now().Truncate(time.Microsecond)
				if c.db.updated == nil {
					c.db.updated = map[string]time.Time{}
				}
				c.db.updated[nodeID] = updated
			}
			rows.values = append(rows.values, row.progressValues(updated))
		}
		return rows, nil
	case strings.Contains(query, "name: GetNodeComponentVersion "):
		rows := &rolloutRowsOrch{columns: []string{"current_version"}}
		component, _ := args[1].Value.(string)
		if version, reported := c.db.components[nodeID][component]; reported {
			rows.values = append(rows.values, []driver.Value{version})
		}
		return rows, nil
	case strings.Contains(query, "name: GetNodeUpdatePhaseForRelease "):
		rows := &rolloutRowsOrch{columns: []string{"phase"}}
		if found && row.target == args[1].Value {
			rows.values = append(rows.values, []driver.Value{row.phase})
		}
		return rows, nil
	case strings.Contains(query, "name: GetNodeUpdatePhase "):
		rows := &rolloutRowsOrch{columns: []string{"phase"}}
		if found {
			rows.values = append(rows.values, []driver.Value{row.phase})
		}
		return rows, nil
	case strings.Contains(query, "name: ListNodeComponents "):
		rows := &rolloutRowsOrch{columns: []string{"component", "current_version"}}
		for component, version := range c.db.components[nodeID] {
			rows.values = append(rows.values, []driver.Value{component, version})
		}
		return rows, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

func (c rolloutConnOrch) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "name: UpdateNodeUpdateProgressIfUnchanged ") {
		return c.saveIfUnchanged(args)
	}
	if strings.Contains(query, "name: StartNodeUpdateAttemptIfUnchanged ") {
		return c.startIfUnchanged(args)
	}
	if strings.Contains(query, "name: RecordNodeMistSend ") {
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		if c.db.mistSends == nil {
			c.db.mistSends = map[string]string{}
		}
		nodeID, _ := args[0].Value.(string)
		pkg, _ := args[1].Value.(string)
		attemptID, _ := args[4].Value.(string)
		target, _ := args[3].Value.(string)
		c.db.mistSends[nodeID+" "+pkg] = attemptID
		if c.db.mistRetries == nil {
			c.db.mistRetries = map[string]*mistRetryOrch{}
		}
		retry := c.db.mistRetries[nodeID+" "+pkg]
		if retry == nil || retry.target != target {
			retry = &mistRetryOrch{target: target}
			c.db.mistRetries[nodeID+" "+pkg] = retry
		}
		retry.attemptID, retry.next = attemptID, nil
		return driver.RowsAffected(1), nil
	}
	if strings.Contains(query, "name: RecordNodeMistUnchanged ") {
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		nodeID, _ := args[0].Value.(string)
		attemptID, _ := args[1].Value.(string)
		for key, retry := range c.db.mistRetries {
			if strings.HasPrefix(key, nodeID+" ") && retry.attemptID == attemptID && retry.next == nil {
				wait := time.Duration(0)
				if retry.unchanged < 4 {
					wait = time.Minute << retry.unchanged
				}
				retry.unchanged++
				next := time.Now().Add(wait)
				retry.next = &next
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "name: RecordNodeUpdateResult ") {
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		if c.db.failRecord != nil {
			return nil, c.db.failRecord
		}
		var saved savedResultOrch
		saved.nodeID, _ = args[0].Value.(string)
		saved.deliveryID, _ = args[1].Value.(string)
		saved.attemptID, _ = args[2].Value.(string)
		saved.outcome, _ = args[5].Value.(string)
		for _, earlier := range c.db.results {
			if saved.deliveryID != "" && earlier.nodeID == saved.nodeID && earlier.deliveryID == saved.deliveryID {
				return driver.RowsAffected(0), nil
			}
		}
		c.db.results = append(c.db.results, saved)
		return driver.RowsAffected(1), nil
	}
	if strings.Contains(query, "name: InsertNodeUpdateProgressIfMissing ") {
		return c.saveIfMissing(args)
	}
	if !strings.Contains(query, "name: UpsertNodeUpdateProgress ") {
		return nil, fmt.Errorf("unexpected exec: %s", query)
	}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	nodeID, _ := args[0].Value.(string)
	row := c.db.progress[nodeID]
	row.target, _ = args[1].Value.(string)
	row.phase, _ = args[2].Value.(string)
	row.lastError, _ = args[3].Value.(string)
	if args[4].Value != nil {
		row.deadline = storedTime(args[4].Value)
	}
	if expected, ok := args[5].Value.(string); ok {
		row.expected = expected
	}
	c.db.progress[nodeID] = row
	if c.db.updated == nil {
		c.db.updated = map[string]time.Time{}
	}
	c.db.saves++
	c.db.updated[nodeID] = time.Unix(int64(c.db.saves), 0)
	return driver.RowsAffected(1), nil
}

type rolloutRowsOrch struct {
	columns []string
	values  [][]driver.Value
}

func (r *rolloutRowsOrch) Columns() []string { return r.columns }
func (r *rolloutRowsOrch) Close() error      { return nil }
func (r *rolloutRowsOrch) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

// Causes a node's MistServer update is held for: this replica owns the
// connection and it lacks the capability, or this replica cannot decide.
var (
	errHoldMissingOrch   = fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrMistRequestLoginMissing)
	errHoldUndecidedOrch = fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrNotConnected)
)

const missingLoginReasonOrch = "did not report that it logs in with every MistServer request"

// rolloutOrch runs reconcile passes for cluster-a against stable:v1.2.3.
type rolloutOrch struct {
	t       *testing.T
	sm      *state.StreamStateManager
	db      *rolloutDBOrch
	qm      *qmcli.GRPCClient
	hold    map[string]error // by node, what the capability check returns
	sendErr error
	sent    []string // "node: component,component", one per delivered update
	// attempts are the attempt IDs of the delivered updates, as sent; last is
	// the newest by node, which deliver echoes as Helmsman does.
	attempts []string
	last     map[string]string
	// relayed names the nodes whose connection another replica holds.
	relayed  map[string]bool
	manifest string
	// paused, noRelease and switching shape the target that reconcileAll reads.
	paused, noRelease, switching bool
	// switchAfterReads makes the target switching from that many target
	// reads on, as a hold that commits during a pass does.
	switchAfterReads, targetReads int
}

func newRolloutOrch(t *testing.T, manifest string, nodes ...string) *rolloutOrch {
	t.Helper()
	r := &rolloutOrch{
		t: t, manifest: manifest, hold: map[string]error{}, sm: state.ResetDefaultManagerForTests(),
		db:   &rolloutDBOrch{progress: map[string]rolloutRowOrch{}, components: map[string]map[string]string{}},
		last: map[string]string{}, relayed: map[string]bool{},
	}
	control.Init(logging.NewLogger(), nil, nil)
	db := sql.OpenDB(r.db)
	prevDB, prevHold, prevSend, prevPush, prevHere := control.GetDB(), mistUpdateHold, sendDesiredStateUpdate, pushOperationalMode, nodeConnectedHere
	control.SetDB(db)
	mistUpdateHold = func(nodeID string) error { return r.hold[nodeID] }
	pushOperationalMode = func(string, ipcpb.NodeOperationalMode) error { return nil }
	nodeConnectedHere = func(nodeID string) bool { return !r.relayed[nodeID] }
	sendDesiredStateUpdate = func(nodeID, attemptID string, update *ipcpb.DesiredStateUpdate) error {
		if r.sendErr != nil {
			return r.sendErr
		}
		var names []string
		for _, component := range update.GetComponents() {
			names = append(names, component.GetComponent())
		}
		sort.Strings(names)
		r.sent = append(r.sent, nodeID+": "+strings.Join(names, ","))
		r.attempts = append(r.attempts, attemptID)
		r.last[nodeID] = attemptID
		return nil
	}
	t.Cleanup(func() {
		mistUpdateHold, sendDesiredStateUpdate, pushOperationalMode, nodeConnectedHere = prevHold, prevSend, prevPush, prevHere
		control.SetDB(prevDB)
		_ = db.Close()
		state.ResetDefaultManagerForTests()
		control.Init(logging.NewLogger(), nil, nil)
	})
	for _, nodeID := range nodes {
		seedNativeNodeOrch(r.sm, nodeID, "cluster-a")
	}
	r.qm = startQMFakeOrch(t, &clusterReleaseFakeOrch{
		listTargets: func(context.Context, *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
			r.targetReads++
			switching := r.switching || (r.switchAfterReads > 0 && r.targetReads > r.switchAfterReads)
			return &quartermasterpb.ListClusterReleaseTargetsResponse{Targets: []*quartermasterpb.ClusterReleaseTarget{{
				ClusterId: "cluster-a", Channel: "stable", TargetVersion: "v1.2.3", RolloutPlanJson: `{"batch_size":1}`, Paused: r.paused,
				ControlCellSwitching: switching,
			}}}, nil
		},
		listReleases: func(context.Context, *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
			if r.noRelease {
				return &quartermasterpb.ListEdgeReleasesResponse{}, nil
			}
			return &quartermasterpb.ListEdgeReleasesResponse{Releases: []*quartermasterpb.EdgeRelease{
				{Channel: "stable", Version: "v1.2.3", ComponentsJson: r.manifest},
			}}, nil
		},
	})
	return r
}

// reconcileAll runs one whole reconciler pass over every target, as the
// ticker does, and returns the updates it delivered.
func (r *rolloutOrch) reconcileAll() []string {
	r.t.Helper()
	r.sent = nil
	if err := ReconcileReleaseTargets(context.Background(), r.qm); err != nil {
		r.t.Fatalf("ReconcileReleaseTargets: %v", err)
	}
	return r.sent
}

// pass runs one reconcile and returns the updates it delivered.
func (r *rolloutOrch) pass() []string {
	r.t.Helper()
	r.sent = nil
	if err := reconcileTarget(context.Background(), r.qm, &quartermasterpb.ClusterReleaseTarget{
		ClusterId: "cluster-a", Channel: "stable", TargetVersion: "v1.2.3", RolloutPlanJson: `{"batch_size":1}`,
	}); err != nil {
		r.t.Fatalf("reconcileTarget: %v", err)
	}
	return r.sent
}

// complete records that the node applied component and its update finished.
func (r *rolloutOrch) complete(nodeID, component, version string) {
	r.db.report(nodeID, component, version)
	r.db.setRow(nodeID, rolloutRowOrch{target: "stable:v1.2.3", phase: "idle"})
}

func (r *rolloutOrch) expectPass(want ...string) {
	r.t.Helper()
	if got := r.pass(); !slices.Equal(got, want) {
		r.t.Fatalf("delivered updates = %q, want %q", got, want)
	}
}

// manifestOrch builds components_json with a linux/amd64 build for each
// "component=version".
func manifestOrch(components ...string) string {
	entries := make([]string, 0, len(components))
	for _, entry := range components {
		name, version, _ := strings.Cut(entry, "=")
		entries = append(entries, fmt.Sprintf(`%q:{"version":%q,"artifacts":{"linux/amd64":{"artifact_url":"https://e/a.tgz","checksum":"sha256:bb"}}}`, name, version))
	}
	return "{" + strings.Join(entries, ",") + "}"
}

func TestReconcileTarget_MistHeldWithoutHelmsmanBuildOrch(t *testing.T) {
	manifest := `{"helmsman":{"version":"v0.3.17","artifacts":{"darwin/arm64":{"artifact_url":"https://e/h.tgz","checksum":"sha256:bb"}}},` +
		strings.TrimPrefix(manifestOrch("mist=v2"), "{")
	r := newRolloutOrch(t, manifest, "edge-1", "edge-2")
	r.hold["edge-1"], r.hold["edge-2"] = errHoldMissingOrch, errHoldMissingOrch

	r.expectPass()
	if row := r.db.row("edge-1"); row.phase != "failed" || !strings.Contains(row.lastError, "release artifact for helmsman is not available") {
		t.Fatalf("recorded state = %+v, want the missing Helmsman build to stay recorded", row)
	}
}

func TestReconcileTarget_MistHeldWithoutHelmsmanInReleaseOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.hold["edge-1"] = errHoldMissingOrch
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})

	r.expectPass()
	row := r.db.row("edge-1")
	if row.phase != "idle" || !strings.Contains(row.lastError, missingLoginReasonOrch) || !strings.Contains(row.lastError, "stable:v1.2.3") {
		t.Errorf("recorded state = %+v, want idle with the reason and the release", row)
	}
	if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
		t.Errorf("node mode = %q, want normal", mode)
	}
	node := []*state.NodeState{{NodeID: "edge-1"}}
	if completedTargetCount(context.Background(), node, "stable:v1.2.3") != 0 {
		t.Error("a held node counted as a completed canary")
	}
	if activeUpdateCount(context.Background(), "cluster-a", node) != 0 {
		t.Error("a held node used rollout budget")
	}
}

func TestReconcileTarget_MistFollowsCapableHelmsmanOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.17", "caddy=v3", "mist=v2"), "edge-1")
	r.hold["edge-1"] = errHoldMissingOrch
	r.db.report("edge-1", "helmsman", "v0.3.16")

	r.expectPass("edge-1: helmsman")
	// The target version is reported while the old process still holds the connection.
	r.complete("edge-1", "helmsman", "v0.3.17")
	r.expectPass("edge-1: caddy")
	r.complete("edge-1", "caddy", "v3")
	r.expectPass()
	if row := r.db.row("edge-1"); row.phase != "idle" || !strings.Contains(row.lastError, missingLoginReasonOrch) {
		t.Fatalf("recorded state = %+v, want idle with the reason", row)
	}
	// The new process connects.
	delete(r.hold, "edge-1")
	r.expectPass("edge-1: mist")
	if row := r.db.row("edge-1"); row.phase != "updating" || row.lastError != "" {
		t.Fatalf("recorded state = %+v, want updating with the reason cleared", row)
	}
}

func TestReconcileTarget_CapableNodeGetsMistOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.17", "mist=v2"), "edge-1")
	r.db.report("edge-1", "helmsman", "v0.3.17")
	r.expectPass("edge-1: mist")
}

func TestReconcileTarget_HeldNodeDoesNotBlockOtherNodesOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	r.hold["edge-1"] = errHoldMissingOrch
	r.expectPass("edge-2: mist")
}

func TestReconcileTarget_RetryAfterFailureStaysHeldOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	r.db.report("edge-2", "mist", "v2")
	// A failure at an earlier target: one at this target is never sent again.
	failed := rolloutRowOrch{target: "stable:v1.2.2", phase: "failed", lastError: "apply failed"}
	r.db.setRow("edge-1", failed)
	r.hold["edge-1"] = errHoldMissingOrch

	r.expectPass()
	if row := r.db.row("edge-1"); row != failed {
		t.Fatalf("recorded state = %+v, want the earlier failure kept", row)
	}
	delete(r.hold, "edge-1")
	r.expectPass("edge-1: mist")
}

// A replica that cannot decide must leave the recorded state to the replica
// that owns the connection, and still update the other components.
func TestReconcileTarget_UndecidedReplicaLeavesMistToOwnerOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2", "caddy=v3"), "edge-1")
	r.hold["edge-1"] = errHoldUndecidedOrch
	before := rolloutRowOrch{target: "stable:v1.2.3", phase: "idle", lastError: "written by the owner"}

	r.expectPass("edge-1: caddy")
	r.db.report("edge-1", "caddy", "v3")
	r.db.setRow("edge-1", before)
	r.expectPass()
	if row := r.db.row("edge-1"); row != before {
		t.Fatalf("recorded state = %+v, want it unchanged", row)
	}
}

func TestReconcileTarget_FenceKeptWhileMistIsHeldOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	r.db.report("edge-2", "mist", "v2")
	if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeMaintenance, control.UpdateOrchestratorModeSetter); err != nil {
		t.Fatal(err)
	}
	r.hold["edge-1"] = errHoldMissingOrch
	r.expectPass()
	if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeMaintenance {
		t.Fatalf("node mode = %q, want its fence kept", mode)
	}
}

func TestReconcileTarget_RollbackMovesMistBeforeHelmsmanOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.16", "mist=v1"), "edge-1")
	r.db.report("edge-1", "helmsman", "v0.3.17")
	r.db.report("edge-1", "mist", "v2")

	r.expectPass("edge-1: mist")
	r.complete("edge-1", "mist", "v1")
	r.expectPass("edge-1: helmsman")
}

func TestReconcileTarget_RollbackWithoutMistKeepsHelmsmanOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.16", "caddy=v3"), "edge-1")
	r.db.report("edge-1", "helmsman", "v0.3.17")
	r.db.report("edge-1", "mist", "v2")

	r.expectPass("edge-1: caddy")
	r.complete("edge-1", "caddy", "v3")
	r.expectPass()
	if row := r.db.row("edge-1"); row.phase != "idle" || !strings.Contains(row.lastError, "Helmsman") {
		t.Fatalf("recorded state = %+v, want idle with the Helmsman reason", row)
	}
}

func TestReconcileTarget_RollbackFromIncapableHelmsmanOrch(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold error
		want []string
	}{
		{"incapable", errHoldMissingOrch, []string{"edge-1: helmsman"}},
		{"undecided", errHoldUndecidedOrch, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.16", "mist=v1"), "edge-1")
			r.db.report("edge-1", "helmsman", "v0.3.17-rc1")
			r.db.report("edge-1", "mist", "v2")
			r.hold["edge-1"] = tc.hold
			r.expectPass(tc.want...)
		})
	}
}
