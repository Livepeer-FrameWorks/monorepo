package grpc

import (
	"context"
	"database/sql"
	"net"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// A machine enrolls through Foghorn or Bridge, so Quartermaster's own peer is
// that service. Every case ends right after the address check: a passed check
// is refused for the token's missing tenant or cluster.
func TestAddressBoundTokenIsComparedWithTheMachineTheServiceSaw(t *testing.T) {
	const service, machine, stranger = "10.88.0.4", "203.0.113.7", "198.51.100.9"
	for _, tc := range []struct {
		name, expected, credential, peer, reported string
		accepted                                   bool
	}{
		{name: "service reports the bound machine", expected: machine + "/32", credential: "service-token", peer: service, reported: machine, accepted: true},
		{name: "previous service token", expected: machine + "/32", credential: "previous-token", peer: service, reported: machine, accepted: true},
		{name: "IPv4 machine on an IPv6 socket", expected: machine + "/32", credential: "service-token", peer: service, reported: "::ffff:" + machine, accepted: true},
		{name: "IPv6 machine", expected: "2001:db8::7/128", credential: "service-token", peer: service, reported: "2001:db8::7", accepted: true},
		{name: "service reports another machine", expected: machine + "/32", credential: "service-token", peer: service, reported: stranger},
		{name: "service on the bound address reports another machine", expected: machine + "/32", credential: "service-token", peer: machine, reported: stranger},
		{name: "caller without a service token claims the address", expected: machine + "/32", peer: stranger, reported: machine},
		{name: "caller with a wrong token claims the address", expected: machine + "/32", credential: "guess", peer: stranger, reported: machine},
		{name: "machine calls directly", expected: machine + "/32", peer: machine, accepted: true},
	} {
		ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(tc.peer), Port: 4000}})
		if tc.credential != "" {
			ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+tc.credential))
		}
		check := func(t *testing.T, err error) {
			t.Helper()
			want := codes.PermissionDenied
			if tc.accepted {
				want = codes.InvalidArgument
			}
			if status.Code(err) != want {
				t.Fatalf("err = %v, want %s", err, want)
			}
		}
		tokens := auth.ServiceTokens{Current: "service-token", Accepted: "previous-token"}
		expires := time.Now().Add(time.Hour)

		t.Run("edge/"+tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			srv.serviceTokens = tokens
			mock.ExpectBegin()
			mock.ExpectQuery(`kind = 'edge_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("token-id", nil, "cluster-1", nil, int32(0), expires, tc.expected))
			mock.ExpectRollback()
			_, err := srv.BootstrapEdgeNode(ctx, &quartermasterpb.BootstrapEdgeNodeRequest{Token: "bound", ClientIp: tc.reported})
			check(t, err)
		})
		t.Run("infrastructure/"+tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			srv.serviceTokens = tokens
			mock.ExpectBegin()
			mock.ExpectQuery(`kind = 'infrastructure_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip", "metadata"}).
				AddRow("token-id", nil, "", nil, int32(0), expires, tc.expected, []byte("{}")))
			mock.ExpectRollback()
			_, err := srv.BootstrapInfrastructureNode(ctx, &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "bound", NodeType: "core", ClientIp: tc.reported})
			check(t, err)
		})
		t.Run("replay/"+tc.name, func(t *testing.T) {
			srv, db, mock := newMockQuartermasterServer(t)
			srv.serviceTokens = tokens
			mock.ExpectBegin()
			mock.ExpectQuery(`FROM quartermaster.bootstrap_tokens`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "cluster_id", "expires_at", "expected_ip"}).
				AddRow(nil, "cluster-1", expires, tc.expected))
			if tc.accepted {
				mock.ExpectQuery(`FROM quartermaster.infrastructure_nodes`).WillReturnError(sql.ErrNoRows)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = srv.bootstrapReplay(ctx, tx, "bound", "node-1", "key", tc.reported)
			if tc.accepted != (err == nil) {
				t.Fatalf("err = %v, accepted should be %v", err, tc.accepted)
			}
		})
	}
}
