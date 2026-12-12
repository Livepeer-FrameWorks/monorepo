package grpc

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type refusingClipOwner struct {
	foghornpb.UnimplementedClipControlServiceServer
	err error
}

func (o *refusingClipOwner) DeleteClip(context.Context, *sharedpb.DeleteClipRequest) (*sharedpb.DeleteClipResponse, error) {
	return nil, o.err
}

// A Foghorn refusal of the caller's request (InvalidArgument, NotFound, FailedPrecondition) reaches the caller with
// its code and is logged below error, a missing resource and a cancelled call at debug; only a Foghorn fault
// (Internal) logs at error. The call goes through the real Foghorn gRPC client against a gRPC server that answers
// with the status under test.
func TestFoghornArtifactCallLogsByStatusClass(t *testing.T) {
	cases := []struct {
		code codes.Code
		want logrus.Level
	}{
		{codes.InvalidArgument, logrus.InfoLevel},
		{codes.NotFound, logrus.DebugLevel},
		{codes.Canceled, logrus.DebugLevel},
		{codes.FailedPrecondition, logrus.InfoLevel},
		{codes.Unavailable, logrus.WarnLevel},
		{codes.Internal, logrus.ErrorLevel},
	}
	for _, tc := range cases {
		t.Run(tc.code.String(), func(t *testing.T) {
			s, mock, closeDB := newMockServer(t)
			t.Cleanup(closeDB)
			logger, logs := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			s.logger = logger
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			rpc := grpc.NewServer()
			foghornpb.RegisterClipControlServiceServer(rpc, &refusingClipOwner{err: status.Error(tc.code, "refused")})
			go func() { _ = rpc.Serve(listener) }()
			t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
			pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
			t.Cleanup(func() { _ = pool.Close() })
			s.foghornPool, s.routeCacheTTL = pool, time.Minute
			s.routeCache = map[string]*clusterRoute{"tenant": {
				clusterID: "primary", foghornAddr: "unreachable.invalid:1", resolvedAt: time.Now(),
				clusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "owner", FoghornGrpcAddr: listener.Addr().String()}},
			}}
			mock.ExpectQuery("FROM commodore.clips").WithArgs("hash", "tenant").
				WillReturnRows(sqlmock.NewRows([]string{"stream_id", "origin_cluster_id"}).AddRow("stream", "owner"))

			_, err = s.DeleteClip(ctxAs("user-7", "tenant", "owner"), &sharedpb.DeleteClipRequest{ClipHash: "hash"})
			if status.Code(err) != tc.code {
				t.Fatalf("caller got %v, want code %s", err, tc.code)
			}
			var found bool
			for _, entry := range logs.AllEntries() {
				if entry.Message != "Failed to delete clip via Foghorn" {
					continue
				}
				found = true
				if entry.Level != tc.want {
					t.Fatalf("Foghorn %s logged at %s, want %s", tc.code, entry.Level, tc.want)
				}
			}
			if !found {
				t.Fatal("the failed Foghorn call was not logged")
			}
		})
	}
}

type refusingIngestResolver struct {
	foghornpb.UnimplementedViewerControlServiceServer
	err error
}

func (o *refusingIngestResolver) ResolveIngestEndpoint(context.Context, *sharedpb.IngestEndpointRequest) (*sharedpb.IngestEndpointResponse, error) {
	return nil, o.err
}

// Ingest endpoint resolution classifies a failed Foghorn call through the same helper as the artifact calls: a key
// Foghorn does not know or a caller that went away is not a platform fault and never logs at error.
func TestResolveIngestEndpointLogsFoghornFailureByStatusClass(t *testing.T) {
	cases := []struct {
		code codes.Code
		want logrus.Level
	}{
		{codes.NotFound, logrus.DebugLevel},
		{codes.Canceled, logrus.DebugLevel},
		{codes.Unavailable, logrus.WarnLevel},
		{codes.Internal, logrus.ErrorLevel},
	}
	for _, tc := range cases {
		t.Run(tc.code.String(), func(t *testing.T) {
			s, mock, closeDB := newMockServer(t)
			t.Cleanup(closeDB)
			logger, logs := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			s.logger = logger
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			rpc := grpc.NewServer()
			foghornpb.RegisterViewerControlServiceServer(rpc, &refusingIngestResolver{err: status.Error(tc.code, "refused")})
			go func() { _ = rpc.Serve(listener) }()
			t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
			pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
			t.Cleanup(func() { _ = pool.Close() })
			if _, err = pool.GetOrCreate("leased", listener.Addr().String()); err != nil {
				t.Fatal(err)
			}
			s.foghornPool = pool
			mock.ExpectQuery("SELECT tenant_id, active_ingest_cluster_id").WithArgs("sk", int64(activeIngestLease.Seconds())).
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "active_ingest_cluster_id", "lease_fresh"}).AddRow("tenant", "leased", true))

			_, err = s.ResolveIngestEndpoint(t.Context(), &sharedpb.IngestEndpointRequest{StreamKey: "sk"})
			if status.Code(err) != tc.code {
				t.Fatalf("caller got %v, want code %s", err, tc.code)
			}
			var found bool
			for _, entry := range logs.AllEntries() {
				if entry.Message != "Failed to resolve ingest endpoint from Foghorn" {
					continue
				}
				found = true
				if entry.Level != tc.want {
					t.Fatalf("Foghorn %s logged at %s, want %s", tc.code, entry.Level, tc.want)
				}
			}
			if !found {
				t.Fatal("the failed Foghorn call was not logged")
			}
		})
	}
}

// A refresh whose caller went away mid-transaction (the outbox insert or any
// other statement canceled) answers Canceled with a debug line; a database
// fault still logs at error and answers Unavailable.
func TestRefreshSessionClassifiesCallerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		txErr     error
		wantCode  codes.Code
		wantLevel logrus.Level
	}{
		{"caller canceled", context.Canceled, codes.Canceled, logrus.DebugLevel},
		{"database fault", errors.New("connection reset by peer"), codes.Unavailable, logrus.ErrorLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("FROM commodore.refresh_tokens").
				WillReturnRows(sqlmock.NewRows([]string{"user_id", "tenant_id"}).AddRow("user-id", "10000000-0000-4000-8000-0000000000f2"))
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT").WillReturnError(tc.txErr)
			mock.ExpectRollback()
			logger, logs := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			server := &CommodoreServer{db: db, logger: logger}
			_, err = server.RefreshToken(context.Background(), &commodorepb.RefreshTokenRequest{RefreshToken: "refresh"})
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("code = %s (%v), want %s", got, err, tc.wantCode)
			}
			entry := logs.LastEntry()
			if entry == nil || entry.Level != tc.wantLevel || entry.Message != "Failed to refresh session" {
				t.Fatalf("log = %+v, want \"Failed to refresh session\" at %s", entry, tc.wantLevel)
			}
		})
	}
}

// A process-config lookup whose caller went away logs at debug; a Purser fault
// still logs at warn. Both lines of the degraded lookup follow the same rule.
func TestProcessConfigLookupClassifiesCallerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancel    bool
		wantLevel logrus.Level
	}{
		{"caller canceled", true, logrus.DebugLevel},
		{"purser fault", false, logrus.WarnLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &purserEntitlementFake{subscription: func(context.Context, *purserpb.GetSubscriptionRequest) (*purserpb.GetSubscriptionResponse, error) {
				if tc.cancel {
					cancel()
					return nil, status.Error(codes.Canceled, "context canceled")
				}
				return nil, status.Error(codes.Internal, "purser fault")
			}}
			logger, logs := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			server := &CommodoreServer{logger: logger, purserClient: startPurserEntitlementFake(t, fake)}
			if got := server.resolveProcessesJSON(ctx, "10000000-0000-4000-8000-0000000000f2", "", "", "live"); got != "[]" {
				t.Fatalf("degraded process config = %q, want []", got)
			}
			for _, msg := range []string{"Failed to get subscription for process config", "Using available processing policy after lookup failure"} {
				found := false
				for _, entry := range logs.AllEntries() {
					if entry.Message == msg {
						found = true
						if entry.Level != tc.wantLevel {
							t.Errorf("%q at %s, want %s", msg, entry.Level, tc.wantLevel)
						}
					}
				}
				if !found {
					t.Errorf("%q was not logged", msg)
				}
			}
		})
	}
}
