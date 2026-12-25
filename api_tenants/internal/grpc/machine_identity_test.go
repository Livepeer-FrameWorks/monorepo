package grpc

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const lockNodeMachineIdentityQuery = `(?s)SELECT cluster_id, COALESCE\(status, ''\), node_name, node_type,.*FROM quartermaster\.infrastructure_nodes\s+WHERE node_id = \$1\s+FOR UPDATE`

var nodeMachineIdentityColumns = []string{"cluster_id", "status", "node_name", "node_type", "internal_ip", "external_ip",
	"wireguard_ip", "wireguard_public_key", "wireguard_listen_port"}

// fromAddress adds the address a call's connection comes from.
func fromAddress(ctx context.Context, ip string) context.Context {
	return peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40112}})
}

// expectNewNode answers the identity lookup of a registration for a node that
// has no record.
func expectNewNode(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(lockNodeMachineIdentityQuery).WillReturnRows(sqlmock.NewRows(nodeMachineIdentityColumns))
}

// expectRecordedNode answers it with the record of node-1 of cluster-1.
func expectRecordedNode(mock sqlmock.Sqlmock, wireguardIP any) {
	mock.ExpectQuery(lockNodeMachineIdentityQuery).WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows(nodeMachineIdentityColumns).
			AddRow("cluster-1", "active", "core-1", "core", nil, "203.0.113.7", wireguardIP, "key-1", int32(51820)))
}

func registrationOf(change func(*quartermasterpb.CreateNodeRequest)) *quartermasterpb.CreateNodeRequest {
	req := &quartermasterpb.CreateNodeRequest{
		NodeId: "node-1", ClusterId: "cluster-1", NodeName: "core-1", NodeType: "core",
		ExternalIp: ptr("203.0.113.7"), WireguardIp: ptr("10.88.0.7"),
		WireguardPublicKey: ptr("key-1"), WireguardPort: ptr(int32(51820)),
	}
	if change != nil {
		change(req)
	}
	return req
}

// A recorded machine's identity changes only from its recorded private address
// or with an operator's login.
func TestCreateNodeChangesARecordedMachineOnlyFromItsOwnAddress(t *testing.T) {
	changes := map[string]func(*quartermasterpb.CreateNodeRequest){
		"private address":  func(r *quartermasterpb.CreateNodeRequest) { r.WireguardIp = ptr("10.88.0.66") },
		"public key":       func(r *quartermasterpb.CreateNodeRequest) { r.WireguardPublicKey = ptr("key-2") },
		"port":             func(r *quartermasterpb.CreateNodeRequest) { r.WireguardPort = ptr(int32(51999)) },
		"external address": func(r *quartermasterpb.CreateNodeRequest) { r.ExternalIp = ptr("198.51.100.9") },
		"internal address": func(r *quartermasterpb.CreateNodeRequest) { r.InternalIp = ptr("192.0.2.9") },
		"name":             func(r *quartermasterpb.CreateNodeRequest) { r.NodeName = "quartermaster" },
		"type":             func(r *quartermasterpb.CreateNodeRequest) { r.NodeType = "edge" },
	}
	callers := []struct {
		name    string
		ctx     context.Context
		allowed bool
	}{
		{"the machine", fromAddress(serviceCtx(), "10.88.0.7"), true},
		{"the machine on an IPv6 socket", fromAddress(serviceCtx(), "::ffff:10.88.0.7"), true},
		{"another machine", fromAddress(serviceCtx(), "10.88.0.8"), false},
		{"the address it wants to move to", fromAddress(serviceCtx(), "10.88.0.66"), false},
		{"loopback", fromAddress(serviceCtx(), "127.0.0.1"), false},
		{"unknown", serviceCtx(), false},
		{"an operator through a tunnel", fromAddress(fingerprintOperatorCtx(), "127.0.0.1"), true},
	}
	for changeName, change := range changes {
		for _, caller := range callers {
			t.Run(changeName+" from "+caller.name, func(t *testing.T) {
				srv, _, mock := newMockQuartermasterServer(t)
				mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
				mock.ExpectBegin()
				expectSuspension(mock, false)
				expectEnrollmentPause(mock, false)
				expectRecordedNode(mock, "10.88.0.7")
				if caller.allowed {
					expectNodeWritten(mock)
				} else {
					mock.ExpectRollback()
				}
				_, err := srv.CreateNode(caller.ctx, registrationOf(change))
				assertRegistration(t, err, caller.allowed, changeName)
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func expectNodeWritten(mock sqlmock.Sqlmock) {
	mock.ExpectExec(`INSERT INTO quartermaster\.infrastructure_nodes`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	now := time.Now()
	mock.ExpectQuery(`SELECT n\.id, n\.node_id`).WillReturnRows(sqlmock.NewRows(queryNodeColumns).AddRow(
		"uuid-1", "node-1", "cluster-1", "core-1", "core",
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, "gitops_seed", nil, "active", now, now, "tenant-1",
		nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, "{}"))
}

func assertRegistration(t *testing.T, err error, allowed bool, names string) {
	t.Helper()
	if allowed {
		if err != nil {
			t.Fatalf("CreateNode = %v, want success", err)
		}
		return
	}
	// The refusal is read by whoever runs the machine, so its text must reach
	// the caller.
	err = grpcutil.SanitizeError(err)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), names) {
		t.Fatalf("CreateNode = %v, want FailedPrecondition naming %q", err, names)
	}
}

// An agent registers again after every restart and lost sync. That changes
// nothing, so it is accepted from any address.
func TestCreateNodeAcceptsAnUnchangedRegistrationFromAnyAddress(t *testing.T) {
	for _, req := range []*quartermasterpb.CreateNodeRequest{
		registrationOf(nil),
		registrationOf(func(r *quartermasterpb.CreateNodeRequest) {
			r.WireguardIp, r.WireguardPublicKey, r.WireguardPort, r.ExternalIp = nil, nil, nil, nil
		}),
	} {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
		mock.ExpectBegin()
		expectSuspension(mock, false)
		expectEnrollmentPause(mock, false)
		expectRecordedNode(mock, "10.88.0.7")
		expectNodeWritten(mock)
		_, err := srv.CreateNode(fromAddress(serviceCtx(), "10.88.0.8"), req)
		assertRegistration(t, err, true, "")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// A private address can be claimed only from that address, by a machine that
// is new as well as by one that has none recorded.
func TestCreateNodeClaimsAPrivateAddressOnlyFromIt(t *testing.T) {
	noAddress := func(r *quartermasterpb.CreateNodeRequest) { r.WireguardIp = nil }
	for _, tc := range []struct {
		name     string
		recorded bool
		caller   string
		change   func(*quartermasterpb.CreateNodeRequest)
		allowed  bool
	}{
		{"new machine from the address it claims", false, "10.88.0.7", nil, true},
		{"new machine from another address", false, "10.88.0.8", nil, false},
		{"new machine over loopback", false, "127.0.0.1", nil, false},
		{"new machine outside the private network", false, "198.51.100.9", noAddress, true},
		{"recorded without an address, from the address it claims", true, "10.88.0.7", nil, true},
		{"recorded without an address, from another address", true, "10.88.0.8", nil, false},
		{"recorded without an address, changing its key without claiming one", true, "10.88.0.7",
			func(r *quartermasterpb.CreateNodeRequest) { r.WireguardIp = nil; r.WireguardPublicKey = ptr("key-2") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			mock.ExpectBegin()
			expectSuspension(mock, false)
			expectEnrollmentPause(mock, false)
			if tc.recorded {
				expectRecordedNode(mock, nil)
			} else {
				expectNewNode(mock)
			}
			if tc.allowed {
				expectNodeWritten(mock)
			} else {
				mock.ExpectRollback()
			}
			_, err := srv.CreateNode(fromAddress(serviceCtx(), tc.caller), registrationOf(tc.change))
			assertRegistration(t, err, tc.allowed, "")
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Two first registrations of one node can both find no record. The one that
// finds the row written by the other is judged against that row, whichever
// unique constraint of the row it met.
func TestCreateNodeJudgesARaceAgainstTheRowThatWon(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectBegin()
	expectSuspension(mock, false)
	expectEnrollmentPause(mock, false)
	expectNewNode(mock)
	mock.ExpectExec(`(?s)INSERT INTO quartermaster\.infrastructure_nodes.*ON CONFLICT DO NOTHING$`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	mock.ExpectBegin()
	expectSuspension(mock, false)
	expectEnrollmentPause(mock, false)
	expectRecordedNode(mock, "10.88.0.7")
	mock.ExpectRollback()
	_, err := srv.CreateNode(fromAddress(serviceCtx(), "10.88.0.66"),
		registrationOf(func(r *quartermasterpb.CreateNodeRequest) { r.WireguardIp = ptr("10.88.0.66") }))
	assertRegistration(t, err, false, "private address")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSyncMeshAnswersAMachineOnlyAtItsOwnAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"another machine", fromAddress(serviceCtx(), "10.88.0.8")},
		{"loopback", fromAddress(serviceCtx(), "127.0.0.1")},
		{"unknown", serviceCtx()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT host\(wireguard_ip\), wireguard_public_key`).WithArgs("node-1").
				WillReturnRows(sqlmock.NewRows([]string{"wireguard_ip", "wireguard_public_key", "external_ip", "internal_ip", "wireguard_listen_port", "cluster_id"}).
					AddRow("10.88.0.7", "key-1", "203.0.113.7", nil, int32(51820), "cluster-1"))
			_, err := srv.SyncMesh(tc.ctx, &quartermasterpb.InfrastructureSyncRequest{NodeId: "node-1", PublicKey: "key-1", ListenPort: 51820})
			err = grpcutil.SanitizeError(err)
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "private network address") {
				t.Fatalf("SyncMesh = %v, want FailedPrecondition naming the private network address", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
