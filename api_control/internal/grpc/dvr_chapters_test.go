package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type missingDVRChapterOwner struct {
	foghornpb.UnimplementedDVRControlServiceServer
}

func (missingDVRChapterOwner) RetrieveDVRChapter(context.Context, *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, error) {
	return nil, status.Error(codes.NotFound, "chapter not found")
}

func (missingDVRChapterOwner) ListDVRChapters(context.Context, *foghorncontrolpb.ListDVRChaptersRequest) (*foghorncontrolpb.ListDVRChaptersResponse, error) {
	return nil, status.Error(codes.FailedPrecondition, "DVR has no chapter policy")
}

// Foghorn's refusal of a chapter list is a decision about the request. The
// caller gets that code, and it is not logged as a fault.
func TestListDVRChaptersPropagatesARefusal(t *testing.T) {
	s, mock, done := newMockServer(t)
	t.Cleanup(done)
	logger, logs := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	s.logger = logger
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	foghornpb.RegisterDVRControlServiceServer(rpc, missingDVRChapterOwner{})
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	s.foghornPool, s.routeCacheTTL = pool, time.Minute
	s.routeCache = map[string]*clusterRoute{"tenant": {
		clusterID: "primary", foghornAddr: "unreachable.invalid:1", resolvedAt: time.Now(),
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "owner", FoghornGrpcAddr: listener.Addr().String()}},
	}}
	mock.ExpectQuery("FROM commodore.dvr_recordings").WithArgs("dvr", "tenant").
		WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "dvr_hash"}).AddRow("owner", "hash"))
	_, err = s.ListDVRChapters(ctxAs("user", "tenant", "owner"), &foghorncontrolpb.ListDVRChaptersRequest{DvrArtifactId: "dvr"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("refused list returned %v, want FailedPrecondition", err)
	}
	logged := false
	for _, entry := range logs.AllEntries() {
		if entry.Message != "Foghorn.ListDVRChapters failed" {
			continue
		}
		logged = true
		if entry.Level != logrus.InfoLevel {
			t.Fatalf("refused list logged at %s, want info", entry.Level)
		}
	}
	if !logged {
		t.Fatal("refused list was not logged")
	}
}

// A chapter that does not exist for the named range is an answer about the
// request, which API clients ask for many times a minute: the caller gets
// NotFound and the miss logs at debug only.
func TestRetrieveDVRChapterPropagatesMissingChapter(t *testing.T) {
	s, mock, done := newMockServer(t)
	t.Cleanup(done)
	logger, logs := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	s.logger = logger
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	foghornpb.RegisterDVRControlServiceServer(rpc, missingDVRChapterOwner{})
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	s.foghornPool, s.routeCacheTTL = pool, time.Minute
	s.routeCache = map[string]*clusterRoute{"tenant": {
		clusterID: "primary", foghornAddr: "unreachable.invalid:1", resolvedAt: time.Now(),
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "owner", FoghornGrpcAddr: listener.Addr().String()}},
	}}
	mock.ExpectQuery("FROM commodore.dvr_recordings").WithArgs("dvr", "tenant").
		WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "dvr_hash"}).AddRow("owner", "hash"))
	_, err = s.RetrieveDVRChapter(ctxAs("user", "tenant", "owner"), &foghorncontrolpb.RetrieveDVRChapterRequest{DvrArtifactId: "dvr", StartMs: 1, EndMs: 2})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("missing chapter returned %v, want NotFound", err)
	}
	logged := false
	for _, entry := range logs.AllEntries() {
		if entry.Message != "Foghorn.RetrieveDVRChapter failed" {
			continue
		}
		logged = true
		if entry.Level != logrus.DebugLevel {
			t.Fatalf("missing chapter logged at %s, want debug", entry.Level)
		}
		// The miss names the recording and range it was asked for, so a
		// client polling a range that never exists can be found from the log.
		for field, want := range map[string]any{"tenant_id": "tenant", "dvr_hash": "hash", "start_ms": int64(1), "end_ms": int64(2)} {
			if got := entry.Data[field]; got != want {
				t.Fatalf("missing chapter log field %s = %v, want %v", field, got, want)
			}
		}
	}
	if !logged {
		t.Fatal("missing chapter was not logged")
	}
}

// blockingDVRChapterOwner holds each chapter request until its caller goes away.
type blockingDVRChapterOwner struct {
	foghornpb.UnimplementedDVRControlServiceServer
	started chan struct{}
}

func (o blockingDVRChapterOwner) RetrieveDVRChapter(ctx context.Context, _ *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, error) {
	close(o.started)
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

// A chapter request whose client went away while Foghorn worked on it is a
// client fault, not a Commodore or Foghorn failure: the Foghorn client's
// failsafe layer hands back the bare context error, which must log below
// warn and name Canceled as its code.
func TestRetrieveDVRChapterCancelledByTheClientIsNotAFault(t *testing.T) {
	s, mock, done := newMockServer(t)
	t.Cleanup(done)
	logger, logs := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	s.logger = logger
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	owner := blockingDVRChapterOwner{started: make(chan struct{})}
	rpc := grpc.NewServer()
	foghornpb.RegisterDVRControlServiceServer(rpc, owner)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: 30 * time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	s.foghornPool, s.routeCacheTTL = pool, time.Minute
	s.routeCache = map[string]*clusterRoute{"tenant": {
		clusterID: "primary", foghornAddr: "unreachable.invalid:1", resolvedAt: time.Now(),
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "owner", FoghornGrpcAddr: listener.Addr().String()}},
	}}
	mock.ExpectQuery("FROM commodore.dvr_recordings").WithArgs("dvr", "tenant").
		WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "dvr_hash"}).AddRow("owner", "hash"))
	ctx, cancel := context.WithCancel(ctxAs("user", "tenant", "owner"))
	defer cancel()
	go func() {
		<-owner.started
		cancel()
	}()
	if _, err = s.RetrieveDVRChapter(ctx, &foghorncontrolpb.RetrieveDVRChapterRequest{DvrArtifactId: "dvr", StartMs: 1, EndMs: 2}); err == nil {
		t.Fatal("cancelled chapter request succeeded")
	}
	logged := false
	for _, entry := range logs.AllEntries() {
		if entry.Message != "Foghorn.RetrieveDVRChapter failed" {
			continue
		}
		logged = true
		if entry.Level <= logrus.WarnLevel {
			t.Fatalf("cancelled chapter request logged at %s (error %v), want info or debug", entry.Level, entry.Data[logrus.ErrorKey])
		}
		if entry.Data["grpc_code"] != codes.Canceled.String() {
			t.Fatalf("cancelled chapter request logged grpc_code %v, want Canceled", entry.Data["grpc_code"])
		}
	}
	if !logged {
		t.Fatal("cancelled chapter request was not logged")
	}
}

// A bare or wrapped context error classifies by the context condition it
// carries, so every Foghorn artifact call logs a client cancellation as a
// rejection and an expired deadline as retryable.
func TestFoghornCallCodeReadsContextErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want codes.Code
	}{
		{context.Canceled, codes.Canceled},
		{fmt.Errorf("retrieve chapter: %w", context.Canceled), codes.Canceled},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{status.Error(codes.Canceled, "context canceled"), codes.Canceled},
		{status.Error(codes.Internal, "boom"), codes.Internal},
	} {
		if got := foghornCallCode(tc.err); got != tc.want {
			t.Errorf("foghornCallCode(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

// A fixed_interval chapter request whose interval lies outside the bounds
// Foghorn accepts is refused at Commodore with InvalidArgument, before the
// tenant lookup and the Foghorn call, and is not logged as a fault.
func TestDVRChapterRequestsRejectAnOutOfBoundsInterval(t *testing.T) {
	for _, interval := range []int32{0, dvrpolicy.MinChapterIntervalSeconds - 1, dvrpolicy.MaxChapterIntervalSeconds + 1} {
		for name, call := range map[string]func(*CommodoreServer) error{
			"list": func(s *CommodoreServer) error {
				_, err := s.ListDVRChapters(ctxAs("user", "tenant", "owner"), &foghorncontrolpb.ListDVRChaptersRequest{
					DvrArtifactId: "dvr", Mode: "fixed_interval", IntervalSeconds: interval,
				})
				return err
			},
			"retrieve": func(s *CommodoreServer) error {
				_, err := s.RetrieveDVRChapter(ctxAs("user", "tenant", "owner"), &foghorncontrolpb.RetrieveDVRChapterRequest{
					DvrArtifactId: "dvr", Mode: "fixed_interval", IntervalSeconds: interval, StartMs: 1, EndMs: 2,
				})
				return err
			},
		} {
			t.Run(fmt.Sprintf("%s/%d", name, interval), func(t *testing.T) {
				s, mock, done := newMockServer(t)
				t.Cleanup(done)
				logger, logs := logtest.NewNullLogger()
				logger.SetLevel(logrus.DebugLevel)
				s.logger = logger
				wantCode(t, call(s), codes.InvalidArgument)
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
				for _, entry := range logs.AllEntries() {
					if entry.Level <= logrus.WarnLevel {
						t.Fatalf("out-of-bounds interval logged at %s: %s", entry.Level, entry.Message)
					}
				}
			})
		}
	}
}

// assertDVRTenant is the ownership gate for the DVR-chapter pass-through: it
// must reject artifacts not owned by the caller's tenant (NotFound), demand a
// tenant + identifier up front, refuse a row with no origin cluster
// (FailedPrecondition), and on success return the dvr_hash Foghorn keys on —
// NOT the user-supplied identifier.
func TestAssertDVRTenant(t *testing.T) {
	const (
		tenant = "tenant-1"
		ident  = "abc123"
	)

	t.Run("missing_tenant_denied", func(t *testing.T) {
		s, _, done := newMockServer(t)
		defer done()
		_, _, err := s.assertDVRTenant(context.Background(), ident, "")
		wantCode(t, err, codes.PermissionDenied)
	})

	t.Run("missing_identifier_invalid", func(t *testing.T) {
		s, _, done := newMockServer(t)
		defer done()
		_, _, err := s.assertDVRTenant(context.Background(), "", tenant)
		wantCode(t, err, codes.InvalidArgument)
	})

	t.Run("wrong_tenant_not_found", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		// Tenant-scoped WHERE means a foreign artifact simply returns no rows.
		mock.ExpectQuery("FROM commodore.dvr_recordings").
			WithArgs(ident, tenant).
			WillReturnError(sql.ErrNoRows)
		_, _, err := s.assertDVRTenant(context.Background(), ident, tenant)
		wantCode(t, err, codes.NotFound)
	})

	t.Run("missing_origin_cluster_failed_precondition", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FROM commodore.dvr_recordings").
			WithArgs(ident, tenant).
			WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "dvr_hash"}).
				AddRow("", "hash-xyz"))
		_, _, err := s.assertDVRTenant(context.Background(), ident, tenant)
		wantCode(t, err, codes.FailedPrecondition)
	})

	t.Run("happy_returns_cluster_and_canonical_hash", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FROM commodore.dvr_recordings").
			WithArgs(ident, tenant).
			WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "dvr_hash"}).
				AddRow("cluster-eu", "hash-xyz"))
		cluster, hash, err := s.assertDVRTenant(context.Background(), ident, tenant)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cluster != "cluster-eu" {
			t.Errorf("origin cluster = %q, want cluster-eu", cluster)
		}
		// Foghorn keys on dvr_hash; the handler must forward THIS, not `ident`.
		if hash != "hash-xyz" {
			t.Errorf("dvr_hash = %q, want hash-xyz", hash)
		}
	})
}

// The pass-through handlers must reject unauthenticated callers before any DB
// or Foghorn work, and surface a tenant-boundary miss as NotFound.
func TestDVRChapterHandlersAuthGate(t *testing.T) {
	t.Run("retrieve_unauthenticated", func(t *testing.T) {
		s, _, done := newMockServer(t)
		defer done()
		_, err := s.RetrieveDVRChapter(context.Background(), &foghorncontrolpb.RetrieveDVRChapterRequest{DvrArtifactId: "x"})
		wantCode(t, err, codes.Unauthenticated)
	})

	t.Run("list_unauthenticated", func(t *testing.T) {
		s, _, done := newMockServer(t)
		defer done()
		_, err := s.ListDVRChapters(context.Background(), &foghorncontrolpb.ListDVRChaptersRequest{DvrArtifactId: "x"})
		wantCode(t, err, codes.Unauthenticated)
	})

	t.Run("retrieve_wrong_tenant_not_found", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FROM commodore.dvr_recordings").
			WithArgs("x", "t1").
			WillReturnError(sql.ErrNoRows)
		_, err := s.RetrieveDVRChapter(ctxAs("u1", "t1", "owner"), &foghorncontrolpb.RetrieveDVRChapterRequest{DvrArtifactId: "x"})
		wantCode(t, err, codes.NotFound)
	})
}
