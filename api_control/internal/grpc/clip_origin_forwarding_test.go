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
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type clipOriginOwner struct {
	foghornpb.UnimplementedClipControlServiceServer
	requests chan *sharedpb.CreateClipRequest
}

func (o *clipOriginOwner) CreateClip(_ context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error) {
	o.requests <- req
	// Missing fulfilled timing keeps catalog convergence deferred; this test
	// exercises the durable intent and actual cross-service create request.
	return &sharedpb.CreateClipResponse{ClipHash: req.GetClipHash()}, nil
}

// clipOriginLedger is one cell's chapter ledger as FindClipChapterCoverage
// reports it. A legacy cell predates the RPC.
type clipOriginLedger struct {
	foghornpb.UnimplementedDVRControlServiceServer
	requests chan *foghornpb.FindClipChapterCoverageRequest
	coverage *foghornpb.FindClipChapterCoverageResponse
}

func (l *clipOriginLedger) FindClipChapterCoverage(_ context.Context, req *foghornpb.FindClipChapterCoverageRequest) (*foghornpb.FindClipChapterCoverageResponse, error) {
	l.requests <- req
	if l.coverage == nil {
		return &foghornpb.FindClipChapterCoverageResponse{}, nil
	}
	return l.coverage, nil
}

type clipOriginLegacyLedger struct {
	foghornpb.UnimplementedDVRControlServiceServer
}

type clipOriginChapter struct {
	dvrHash, chapterHash string
	coveredStartMs       int64
	coveredEndMs         int64
	registered           bool
}

func TestCreateClipForwardsResolvedOriginToPooledFoghorn(t *testing.T) {
	const tenant = "10000000-0000-4000-8000-000000000001"
	const stream = "30000000-0000-4000-8000-000000000001"
	startUnix := time.Now().Add(-2 * time.Hour).Unix()
	stopUnix := startUnix + 4
	startMs, stopMs := startUnix*1000, stopUnix*1000

	covering := func(dvr string) clipOriginChapter {
		return clipOriginChapter{dvrHash: dvr, chapterHash: dvr + "-chapter", coveredStartMs: startMs, coveredEndMs: stopMs, registered: true}
	}
	partial := clipOriginChapter{dvrHash: "dvr-b", chapterHash: "dvr-b-chapter", coveredStartMs: startMs, coveredEndMs: stopMs - 1000, registered: true}
	unregistered := covering("dvr-a")
	unregistered.registered = false

	for _, tc := range []struct {
		name            string
		wantCluster     string
		wantErr         codes.Code
		unreadRetention bool
		activeAt        *time.Time
		relative        bool
		absolute        bool
		// origins are the DVR origin cells Commodore's catalog lists for the
		// range; nil means the lookup is not expected at all.
		origins  []string
		chapters map[string]clipOriginChapter
		// lookups are the cells expected to answer a coverage lookup.
		lookups []string
		legacy  string
		offline string
		expired string
	}{
		{name: "active private ingest", wantCluster: "private-edge", activeAt: new(time.Now())},
		{
			name: "expired ingest with no recording uses the tenant route", wantCluster: "platform-cell",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{},
		},
		{
			name: "expired ingest recorded only on the tenant default skips lookups", wantCluster: "platform-cell",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"platform-cell"},
		},
		{
			name: "expired ingest routes to the cell whose chapter holds the range", wantCluster: "archive-a",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-a", "platform-cell"},
			chapters: map[string]clipOriginChapter{"archive-a": covering("dvr-a")},
			lookups:  []string{"archive-a", "platform-cell"},
		},
		{
			name: "partial archive coverage keeps the tenant route", wantCluster: "platform-cell",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-b"},
			chapters: map[string]clipOriginChapter{"archive-b": partial}, lookups: []string{"archive-b"},
		},
		{
			name: "an unregistered chapter is not a source", wantCluster: "platform-cell",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-a"},
			chapters: map[string]clipOriginChapter{"archive-a": unregistered}, lookups: []string{"archive-a"},
		},
		{
			name: "two cells holding the range reject before any intent", wantErr: codes.FailedPrecondition, absolute: true,
			origins:  []string{"archive-a", "archive-b"},
			chapters: map[string]clipOriginChapter{"archive-a": covering("dvr-a"), "archive-b": covering("dvr-b")},
			lookups:  []string{"archive-a", "archive-b"},
		},
		{
			name: "a cell without the lookup rejects before any intent", wantErr: codes.Unavailable,
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-a"}, legacy: "archive-a",
		},
		{
			name: "an entitled cell without a control endpoint rejects before any intent", wantErr: codes.Unavailable,
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-a", "archive-b"}, offline: "archive-a",
			chapters: map[string]clipOriginChapter{"archive-b": covering("dvr-b")},
		},
		{
			name: "cells the tenant is no longer entitled to are not asked", wantCluster: "archive-a",
			activeAt: new(time.Now().Add(-time.Hour)), origins: []string{"archive-a", "archive-b", "retired-cell"},
			expired:  "archive-b",
			chapters: map[string]clipOriginChapter{"archive-a": covering("dvr-a")}, lookups: []string{"archive-a"},
		},
		{
			name: "an unread retention choice still creates the clip", wantCluster: "platform-cell", unreadRetention: true,
			activeAt: new(time.Now().Add(-time.Hour)), relative: true,
		},
		{
			name: "media-relative requests keep the tenant route", wantCluster: "platform-cell",
			activeAt: new(time.Now().Add(-time.Hour)), relative: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, closeDB := newMockServer(t)
			t.Cleanup(closeDB)
			s.purserClient = startPurserEntitlementFake(t, &purserEntitlementFake{})
			owners := map[string]*clipOriginOwner{}
			ledgers := map[string]*clipOriginLedger{}
			route := &clusterRoute{clusterID: "platform-cell", resolvedAt: time.Now(), admissionResolvedAt: time.Now()}
			for _, cluster := range []string{"platform-cell", "private-edge", "archive-a", "archive-b", "retired-cell", "untrusted-caller-cluster"} {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				owner := &clipOriginOwner{requests: make(chan *sharedpb.CreateClipRequest, 4)}
				owners[cluster] = owner
				rpc := grpc.NewServer()
				foghornpb.RegisterClipControlServiceServer(rpc, owner)
				if cluster == tc.legacy {
					foghornpb.RegisterDVRControlServiceServer(rpc, &clipOriginLegacyLedger{})
				} else {
					ledger := &clipOriginLedger{requests: make(chan *foghornpb.FindClipChapterCoverageRequest, 4)}
					if chapter, ok := tc.chapters[cluster]; ok {
						ledger.coverage = &foghornpb.FindClipChapterCoverageResponse{
							PlaybackArtifactHash: chapter.chapterHash, DvrArtifactHash: chapter.dvrHash,
							CoveredStartMs: chapter.coveredStartMs, CoveredEndMs: chapter.coveredEndMs,
						}
					}
					ledgers[cluster] = ledger
					foghornpb.RegisterDVRControlServiceServer(rpc, ledger)
				}
				go func() { _ = rpc.Serve(listener) }()
				t.Cleanup(func() { rpc.Stop(); _ = listener.Close() })

				if cluster == "retired-cell" {
					// Reachable, but outside the tenant's entitlement.
					route.clusterPeers = append(route.clusterPeers, &clusterpeerpb.TenantClusterPeer{ClusterId: cluster, FoghornGrpcAddr: listener.Addr().String()})
					continue
				}
				peer := &clusterpeerpb.TenantClusterPeer{
					ClusterId: cluster, FoghornGrpcAddr: listener.Addr().String(), HealthStatus: "healthy",
					AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER, AccessActive: true,
				}
				if cluster == tc.expired {
					peer.AccessExpiresAt = timestamppb.New(time.Now().Add(-time.Second))
				}
				route.admissionPeers = append(route.admissionPeers, peer)
				switch cluster {
				case tc.offline:
					peer.HealthStatus = "offline"
				case route.clusterID:
					route.foghornAddr = listener.Addr().String()
				default:
					route.clusterPeers = append(route.clusterPeers, peer)
				}
			}
			pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
			t.Cleanup(func() { _ = pool.Close() })
			s.foghornPool, s.routeCacheTTL = pool, time.Minute
			s.routeCache = map[string]*clusterRoute{tenant: route}

			var activeCluster, activeAt any
			if tc.activeAt != nil {
				activeCluster, activeAt = "private-edge", *tc.activeAt
			}
			mock.ExpectQuery("GetClipSourceStream").WithArgs(stream, tenant).
				WillReturnRows(sqlmock.NewRows([]string{"internal_name", "active_ingest_cluster_id", "active_ingest_cluster_updated_at", "requires_auth", "playback_policy", "playback_webhook_secret_enc"}).
					AddRow("stream-internal", activeCluster, activeAt, false, "public", nil))
			if tc.origins != nil {
				rows := sqlmock.NewRows([]string{"origin_cluster_id"})
				for _, origin := range tc.origins {
					rows.AddRow(origin)
				}
				mock.ExpectQuery("ListClipChapterOriginClusters").
					WithArgs(tenant, stream, time.Unix(stopUnix, 0).Add(clipChapterCaptureSkew), time.Unix(startUnix, 0).Add(-clipChapterCaptureSkew), int32(maxClipChapterOrigins+1)).
					WillReturnRows(rows)
			}
			for _, cluster := range tc.lookups {
				chapter, ok := tc.chapters[cluster]
				if !ok || chapter.coveredStartMs > startMs || chapter.coveredEndMs < stopMs {
					continue
				}
				mock.ExpectQuery("ClipChapterRegisteredAtOrigin").
					WithArgs(tenant, stream, chapter.dvrHash, cluster, chapter.chapterHash).
					WillReturnRows(sqlmock.NewRows([]string{"registered"}).AddRow(chapter.registered))
			}
			if tc.wantErr == codes.OK {
				for range 2 {
					mock.ExpectQuery("ArtifactIdentifierExists").WithArgs(sqlmock.AnyArg()).
						WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
				}
			}
			if tc.unreadRetention {
				mock.ExpectQuery("GetStreamRetentionOverrides").WithArgs(stream, tenant).WillReturnError(errors.New("override read failed"))
			}
			if tc.wantErr == codes.OK {
				if !tc.unreadRetention {
					mock.ExpectQuery("GetStreamRetentionOverrides").WithArgs(stream, tenant).
						WillReturnRows(sqlmock.NewRows([]string{"stream_id", "dvr_retention_days_override", "clip_retention_days_override"}).AddRow(stream, nil, 30))
				}
				mock.ExpectQuery("UpsertArtifactCreationIntent").
					WithArgs(tenant, "clip", sqlmock.AnyArg(), sqlmock.AnyArg(), tc.wantCluster, sqlmock.AnyArg()).
					WillReturnRows(sqlmock.NewRows([]string{"request_id"}).AddRow("request-1"))
			}

			req := &sharedpb.CreateClipRequest{
				StreamId: proto.String(stream), ClusterId: "untrusted-caller-cluster",
				Mode: sharedpb.ClipMode_CLIP_MODE_DURATION, StartUnix: proto.Int64(startUnix), DurationSec: proto.Int64(stopUnix - startUnix),
			}
			switch {
			case tc.absolute:
				req.Mode, req.StopUnix, req.DurationSec = sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, proto.Int64(stopUnix), nil
			case tc.relative:
				req.Mode, req.StartUnix, req.StartMs, req.StopMs = sharedpb.ClipMode_CLIP_MODE_RELATIVE, nil, proto.Int64(10), proto.Int64(14)
			}
			_, err := s.CreateClip(ctxAs("user-1", tenant, "owner"), req)
			if status.Code(err) != tc.wantErr {
				t.Fatalf("CreateClip = %v, want status %s", err, tc.wantErr)
			}

			wantLookups := map[string]bool{}
			for _, cluster := range tc.lookups {
				wantLookups[cluster] = true
			}
			for cluster, ledger := range ledgers {
				got := len(ledger.requests)
				if !wantLookups[cluster] {
					if got != 0 {
						t.Errorf("%s answered %d coverage lookups, want none", cluster, got)
					}
					continue
				}
				if got != 1 {
					t.Errorf("%s answered %d coverage lookups, want 1", cluster, got)
					continue
				}
				lookup := <-ledger.requests
				if lookup.GetTenantId() != tenant || lookup.GetStreamInternalName() != "stream-internal" ||
					lookup.GetRangeStartMs() != startMs || lookup.GetRangeEndMs() != stopMs {
					t.Errorf("%s coverage lookup = %v, want tenant %s stream-internal [%d,%d)", cluster, lookup, tenant, startMs, stopMs)
				}
			}
			for cluster, owner := range owners {
				got := len(owner.requests)
				if cluster != tc.wantCluster {
					if got != 0 {
						t.Errorf("%s received %d clip creates, want none", cluster, got)
					}
					continue
				}
				if got != 1 {
					t.Errorf("%s received %d clip creates, want 1", cluster, got)
					continue
				}
				create := <-owner.requests
				if create.GetClusterId() != cluster || create.GetTenantId() != tenant || create.GetStreamInternalName() != "stream-internal" ||
					create.GetRequestId() != "request-1" || create.GetClipHash() == "" {
					t.Errorf("%s clip create = %v, want this cluster's durable identity", cluster, create)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHistoricalClipRangeMatchesFoghornUnixModes(t *testing.T) {
	now := time.Unix(1_700_000_100, 0)
	for _, tc := range []struct {
		name               string
		req                *sharedpb.CreateClipRequest
		wantStart, wantEnd int64
		wantOK             bool
	}{
		{"absolute stop wins over duration", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, StartUnix: proto.Int64(1_700_000_000), StopUnix: proto.Int64(1_700_000_010), DurationSec: proto.Int64(99)}, 1_700_000_000_000, 1_700_000_010_000, true},
		{"absolute with duration only", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, StartUnix: proto.Int64(1_700_000_000), DurationSec: proto.Int64(5)}, 1_700_000_000_000, 1_700_000_005_000, true},
		{"unspecified mode reads as absolute", &sharedpb.CreateClipRequest{StartUnix: proto.Int64(1_700_000_000), StopUnix: proto.Int64(1_700_000_010)}, 1_700_000_000_000, 1_700_000_010_000, true},
		{"duration mode ignores stop_unix", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_DURATION, StartUnix: proto.Int64(1_700_000_000), StopUnix: proto.Int64(1_700_000_090), DurationSec: proto.Int64(5)}, 1_700_000_000_000, 1_700_000_005_000, true},
		{"duration from media time needs the live clock", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_DURATION, StartMs: proto.Int64(10), DurationSec: proto.Int64(5)}, 0, 0, false},
		{"clip now is relative to the live point", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_CLIP_NOW, StartUnix: proto.Int64(-30), DurationSec: proto.Int64(30)}, 0, 0, false},
		{"an end after now is not historical", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, StartUnix: proto.Int64(1_700_000_090), StopUnix: proto.Int64(1_700_000_200)}, 0, 0, false},
		{"an empty range is not historical", &sharedpb.CreateClipRequest{Mode: sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, StartUnix: proto.Int64(1_700_000_010), StopUnix: proto.Int64(1_700_000_010)}, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := historicalClipRange(tc.req, now)
			if ok != tc.wantOK || start != tc.wantStart || end != tc.wantEnd {
				t.Fatalf("historicalClipRange = [%d,%d) %v, want [%d,%d) %v", start, end, ok, tc.wantStart, tc.wantEnd, tc.wantOK)
			}
		})
	}
}
