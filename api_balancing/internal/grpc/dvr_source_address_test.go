package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/netip"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Address decisions in these tests do not use a real resolver: every name has a
// public address, unless a test sets its own lookup.
func init() {
	control.SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	})
}

func TestDVRSourceHandoffChecksSourceAddress(t *testing.T) {
	const private = "dtsc://10.1.2.3:4200/live+stream"
	for owner, want := range map[string]string{"owner": private, "other": "", "": ""} {
		t.Run("source owner "+owner, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "source", "", "", "source-cluster", nil)
			sm.SetNodeConnectionInfo(t.Context(), "storage", "", "", "dest-cluster", nil)
			t.Cleanup(control.SetupTestRelayAddresses(func(string) *mediaauthoritypb.TenantAuthority {
				return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
					{ClusterId: "source-cluster", OwnerTenantId: owner, ClusterClass: "tenant_private"},
					{ClusterId: "dest-cluster", OwnerTenantId: "owner", ClusterClass: "tenant_private"},
				}}
			}, nil))
			stream := &fakeControlStream{}
			t.Cleanup(control.SetupTestRegistry("storage", stream))
			server := &FoghornGRPCServer{logger: logging.NewLogger()}
			dispatchHandoffForTest(t, server, jobs.DVRStartDispatch{
				NodeID: "storage", SourceNodeID: "source", SourceBaseURL: private, SourceRuntimeName: "live+stream",
				PreviousSourceRuntimeName: "live+previous", InternalName: "stream",
			})
			var got []string
			for _, message := range stream.sent {
				if start := message.GetDvrStartRequest(); start != nil {
					got = append(got, start.GetSourceBaseUrl())
				}
			}
			if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0] != want) {
				t.Fatalf("sent sources %q, want %q", got, want)
			}
		})
	}
}

func dispatchHandoffForTest(t *testing.T, server *FoghornGRPCServer, dispatch jobs.DVRStartDispatch) {
	t.Helper()
	server.dispatchDVRSourceHandoff(t.Context(), "tenant", "recording", dispatch)
}

func relayAuthorityRows(t *testing.T, tenantID, sourceOwner string) *sqlmock.Rows {
	t.Helper()
	payload, err := proto.Marshal(&mediaauthoritypb.TenantAuthority{
		TenantId: tenantID, Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			{ClusterId: "source-cluster", OwnerTenantId: sourceOwner, ClusterClass: "tenant_private"},
			{ClusterId: "dest-cluster", OwnerTenantId: "owner", ClusterClass: "tenant_private"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	return sqlmock.NewRows([]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"}).
		AddRow(payload, digest[:], time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), 1, true)
}

func relayAuthorityDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	t.Cleanup(control.SetupTestRelayAuthorityDB(database))
	return mock
}

func sentRecordingSources(stream *fakeControlStream) []string {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	var sources []string
	for _, message := range stream.sent {
		if start := message.GetDvrStartRequest(); start != nil {
			sources = append(sources, start.GetSourceBaseUrl())
		}
	}
	return sources
}

func TestDVRSourceHandoffWaitsForAuthority(t *testing.T) {
	for _, source := range []string{"dtsc://10.1.2.3:4200/live+stream", "dtsc://9.9.9.9:4200/live+stream"} {
		sm := state.ResetDefaultManagerForTests()
		t.Cleanup(sm.Shutdown)
		sm.SetNodeConnectionInfo(t.Context(), "source", "", "", "source-cluster", nil)
		sm.SetNodeConnectionInfo(t.Context(), "storage", "", "", "dest-cluster", nil)
		authority := relayAuthorityDB(t)
		authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnError(errors.New("database unavailable"))
		authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, "tenant", "owner"))
		stream := &fakeControlStream{}
		t.Cleanup(control.SetupTestRegistry("storage", stream))
		server := &FoghornGRPCServer{logger: logging.NewLogger()}
		dispatch := jobs.DVRStartDispatch{
			NodeID: "storage", SourceNodeID: "source", SourceBaseURL: source, SourceRuntimeName: "live+stream",
			PreviousSourceRuntimeName: "live+previous", InternalName: "stream",
		}
		dispatchHandoffForTest(t, server, dispatch)
		if got := sentRecordingSources(stream); len(got) != 0 {
			t.Errorf("%s: sent %q after a failed read, want nothing", source, got)
			continue
		}
		dispatchHandoffForTest(t, server, dispatch)
		if got := sentRecordingSources(stream); len(got) != 1 || got[0] != source {
			t.Errorf("%s: sent %q after a read that worked", source, got)
		}
	}
}

func (f *commodoreIngestFake) RegisterDVR(context.Context, *commodorepb.RegisterDVRRequest) (*commodorepb.RegisterDVRResponse, error) {
	return &commodorepb.RegisterDVRResponse{DvrHash: "recording", InternalName: "recording-name", StreamId: "20000000-0000-0000-0000-000000000001"}, nil
}

// A start is only refused before its row exists when the facts refuse its
// source. A failed read keeps the row, so that recovery can send the start.
func TestStartDVRWithoutAuthority(t *testing.T) {
	const tenant, private, public = "10000000-0000-0000-0000-000000000001", "10.1.2.3", "9.9.9.9"
	failed := errors.New("database unavailable")
	for name, test := range map[string]struct {
		host, owner string
		reads       []error
		saved       bool
		code        codes.Code
		sent        int
	}{
		"reads work":                     {private, "owner", []error{nil, nil}, true, codes.OK, 1},
		"first read fails":               {private, "owner", []error{failed, nil}, true, codes.OK, 1},
		"second read fails":              {private, "owner", []error{nil, failed}, true, codes.Unavailable, 0},
		"both reads fail":                {private, "owner", []error{failed, failed}, true, codes.Unavailable, 0},
		"both reads fail, public source": {public, "other", []error{failed, failed}, true, codes.Unavailable, 0},
		"different owner":                {private, "other", []error{nil}, false, codes.FailedPrecondition, 0},
	} {
		t.Run(name, func(t *testing.T) {
			startCommodoreIngestFake(t, &commodoreIngestFake{})
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			seedRecordingNode(t, sm, "source", test.host, "source-cluster", false)
			seedRecordingNode(t, sm, "storage", "10.9.9.9", "dest-cluster", true)
			stream := &fakeControlStream{}
			t.Cleanup(control.SetupTestRegistry("storage", stream))
			previousRegistry := control.StreamRegistryInstance
			control.SetStreamRegistry(nil)
			t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
			authority := relayAuthorityDB(t)
			for _, err := range test.reads {
				read := authority.ExpectQuery("GetLocalTenantSourceAuthority")
				if err != nil {
					read.WillReturnError(err)
				} else {
					read.WillReturnRows(relayAuthorityRows(t, tenant, test.owner))
				}
			}
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			mock.ExpectQuery("FindActiveDVRForStream").WillReturnError(sql.ErrNoRows)
			if test.saved {
				mock.ExpectBegin()
				mock.ExpectExec("AcquireDVRStartLock").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectQuery("FindDVRStartRaceWinner").WillReturnError(sql.ErrNoRows)
				mock.ExpectExec("InsertRequestedDVRArtifact").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
				mock.ExpectExec("MarkDVRStarting").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			lb := balancer.NewLoadBalancer(logging.NewLogger())
			lb.SetClusterAccessAuthorizer(func(string, string) bool { return true })
			server := NewFoghornGRPCServer(database, logging.NewLogger(), lb, nil, nil, nil, nil, nil)

			_, err = server.StartDVRWithSourceHint(t.Context(), &sharedpb.StartDVRRequest{TenantId: tenant, InternalName: "stream"}, "source")
			if status.Code(err) != test.code {
				t.Errorf("result = %v, want %v", err, test.code)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("saved start, want %v: %v", test.saved, err)
			}
			if err := authority.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			got := sentRecordingSources(stream)
			if len(got) != test.sent || (len(got) == 1 && got[0] != "dtsc://"+test.host+":4200/stream") {
				t.Errorf("sent sources %q, want %d", got, test.sent)
			}
		})
	}
}

func seedRecordingNode(t *testing.T, sm *state.StreamStateManager, nodeID, host, cluster string, storage bool) {
	t.Helper()
	sm.SetNodeInfo(nodeID, "http://"+host+":8080", true, nil, nil, "", "", map[string]any{"DTSC": "dtsc://HOST:4200/$"})
	sm.UpdateNodeMetrics(nodeID, state.NodeMetrics{
		CPU: 10, RAMMax: 16_000_000_000, BWLimit: 1_000_000_000, UpSpeed: 1_000, CapStorage: storage,
		StorageCapacityBytes: 1 << 40,
	})
	sm.TouchNode(nodeID, true)
	sm.SetNodeConnectionInfo(t.Context(), nodeID, "", "", cluster, nil)
	sm.SetProbeVerified(nodeID, true)
}

// A recording is stored on a node that may read its source. A storage node of
// another owner with a better score must not win over the source's own storage
// when it may only use public addresses and the source has a private one.
func TestStartDVRPicksStorageThatMayReadTheSource(t *testing.T) {
	const tenant, private = "10000000-0000-0000-0000-000000000001", "10.1.2.3"
	startCommodoreIngestFake(t, &commodoreIngestFake{})
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	seedRecordingNode(t, sm, "source", private, "source-cluster", true)
	sm.UpdateNodeMetrics("source", state.NodeMetrics{
		CPU: 70, RAMMax: 16_000_000_000, BWLimit: 1_000_000_000, UpSpeed: 1_000, CapStorage: true,
		StorageCapacityBytes: 1 << 40,
	})
	seedRecordingNode(t, sm, "storage", "10.9.9.9", "dest-cluster", true)
	sourceStream, storageStream := &fakeControlStream{}, &fakeControlStream{}
	t.Cleanup(control.SetupTestRegistryNodes(map[string]ipcpb.HelmsmanControl_ConnectServer{"source": sourceStream, "storage": storageStream}))
	previousRegistry := control.StreamRegistryInstance
	control.SetStreamRegistry(nil)
	t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
	authority := relayAuthorityDB(t)
	authority.MatchExpectationsInOrder(false)
	for range 4 {
		authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, tenant, "other"))
	}
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mock.ExpectQuery("FindActiveDVRForStream").WillReturnError(sql.ErrNoRows)
	mock.ExpectBegin()
	mock.ExpectExec("AcquireDVRStartLock").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FindDVRStartRaceWinner").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("InsertRequestedDVRArtifact").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec("MarkDVRStarting").WillReturnResult(sqlmock.NewResult(0, 1))
	lb := balancer.NewLoadBalancer(logging.NewLogger())
	lb.SetClusterAccessAuthorizer(func(string, string) bool { return true })
	server := NewFoghornGRPCServer(database, logging.NewLogger(), lb, nil, nil, nil, nil, nil)

	resp, err := server.StartDVRWithSourceHint(t.Context(), &sharedpb.StartDVRRequest{TenantId: tenant, InternalName: "stream"}, "source")
	if err != nil {
		t.Fatalf("start refused: %v", err)
	}
	if resp.GetStorageNodeId() != "source" {
		t.Errorf("stored on %q, want the source node", resp.GetStorageNodeId())
	}
	if got := sentRecordingSources(storageStream); len(got) != 0 {
		t.Errorf("sent the other owner's storage node %q", got)
	}
	if got := sentRecordingSources(sourceStream); len(got) != 1 || got[0] != "" {
		t.Errorf("sent the source node %q, want one start that reads locally", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Choosing among storage nodes never lets one of them read a source the rules refuse it.
func TestStartDVRRefusedWhenNoStorageMayReadTheSource(t *testing.T) {
	const tenant = "10000000-0000-0000-0000-000000000001"
	startCommodoreIngestFake(t, &commodoreIngestFake{})
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	seedRecordingNode(t, sm, "source", "10.1.2.3", "source-cluster", false)
	seedRecordingNode(t, sm, "storage", "10.9.9.9", "dest-cluster", true)
	seedRecordingNode(t, sm, "storage-2", "10.9.9.8", "dest-cluster", true)
	streams := map[string]ipcpb.HelmsmanControl_ConnectServer{"storage": &fakeControlStream{}, "storage-2": &fakeControlStream{}}
	t.Cleanup(control.SetupTestRegistryNodes(streams))
	previousRegistry := control.StreamRegistryInstance
	control.SetStreamRegistry(nil)
	t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
	authority := relayAuthorityDB(t)
	authority.MatchExpectationsInOrder(false)
	for range 4 {
		authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, tenant, "other"))
	}
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mock.ExpectQuery("FindActiveDVRForStream").WillReturnError(sql.ErrNoRows)
	lb := balancer.NewLoadBalancer(logging.NewLogger())
	lb.SetClusterAccessAuthorizer(func(string, string) bool { return true })
	server := NewFoghornGRPCServer(database, logging.NewLogger(), lb, nil, nil, nil, nil, nil)

	_, err = server.StartDVRWithSourceHint(t.Context(), &sharedpb.StartDVRRequest{TenantId: tenant, InternalName: "stream"}, "source")
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("result = %v, want FailedPrecondition", err)
	}
	for node, stream := range streams {
		if got := sentRecordingSources(stream.(*fakeControlStream)); len(got) != 0 {
			t.Errorf("sent %s %q", node, got)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("saved a start: %v", err)
	}
}

// A recording is stored in the cluster its stream belongs to when a storage
// node there may read the source, and its origin is its storage node's cluster.
// A better-scored storage node of another cluster that the tenant may use must
// not record it under the stream's origin: only nodes of the origin cluster may
// store the recording's chapters, so every chapter would stay unstored.
func TestStartDVRStoresInTheStreamsClusterAndRecordsItsStorageCluster(t *testing.T) {
	const tenant, private = "10000000-0000-0000-0000-000000000001", "10.1.2.3"
	startCommodoreIngestFake(t, &commodoreIngestFake{})
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	seedRecordingNode(t, sm, "source", private, "source-cluster", true)
	sm.UpdateNodeMetrics("source", state.NodeMetrics{
		CPU: 70, RAMMax: 16_000_000_000, BWLimit: 1_000_000_000, UpSpeed: 1_000, CapStorage: true,
		StorageCapacityBytes: 1 << 40,
	})
	seedRecordingNode(t, sm, "storage", "10.9.9.9", "dest-cluster", true)
	sourceStream, storageStream := &fakeControlStream{}, &fakeControlStream{}
	t.Cleanup(control.SetupTestRegistryNodes(map[string]ipcpb.HelmsmanControl_ConnectServer{"source": sourceStream, "storage": storageStream}))
	previousRegistry := control.StreamRegistryInstance
	control.SetStreamRegistry(nil)
	t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
	authority := relayAuthorityDB(t)
	authority.MatchExpectationsInOrder(false)
	for range 4 {
		authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, tenant, "owner"))
	}
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mock.ExpectQuery("FindActiveDVRForStream").WillReturnError(sql.ErrNoRows)
	mock.ExpectBegin()
	mock.ExpectExec("AcquireDVRStartLock").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FindDVRStartRaceWinner").WillReturnError(sql.ErrNoRows)
	any := sqlmock.AnyArg()
	mock.ExpectExec("InsertRequestedDVRArtifact").
		WithArgs(any, any, any, any, any, any, any, sql.NullString{String: "source-cluster", Valid: true}, any, any, any, any, any, any, any).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec("MarkDVRStarting").WillReturnResult(sqlmock.NewResult(0, 1))
	lb := balancer.NewLoadBalancer(logging.NewLogger())
	lb.SetClusterAccessAuthorizer(func(string, string) bool { return true })
	server := NewFoghornGRPCServer(database, logging.NewLogger(), lb, nil, nil, nil, nil, nil)

	resp, err := server.StartDVRWithSourceHint(t.Context(), &sharedpb.StartDVRRequest{TenantId: tenant, InternalName: "stream", ClusterId: "source-cluster"}, "source")
	if err != nil {
		t.Fatalf("start refused: %v", err)
	}
	if resp.GetStorageNodeId() != "source" {
		t.Errorf("stored on %q, want the storage node of the stream's cluster", resp.GetStorageNodeId())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("recorded origin, want source-cluster: %v", err)
	}
}
