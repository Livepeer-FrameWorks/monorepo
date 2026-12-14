package grpc

import (
	"context"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Each cell keeps its own chapter ledger, and Foghorn cuts a clip only from
// chapters in its own ledger. Once a stream's ingest lease has expired, a
// historical clip must therefore be created on the cell whose recording holds
// the range, which need not be the tenant's default route.

// maxClipChapterOrigins bounds the cells asked about one clip. A stream's
// recordings overlapping one range live on a handful of cells at most.
const maxClipChapterOrigins = 16

// clipChapterCaptureSkew widens the catalog's capture window when choosing
// candidate recordings, so clock skew between the media timestamps a chapter
// records and the capture times projected into Commodore cannot drop the cell
// that holds the range.
const clipChapterCaptureSkew = 5 * time.Minute

// clipChapterLookupTimeout bounds the whole lookup, across every cell.
const clipChapterLookupTimeout = 5 * time.Second

// historicalClipRange returns the wall-clock range of a request whose bounds
// are explicit Unix times, resolved as Foghorn resolves them. Media-relative
// and clip-now requests depend on the live stream clock and report ok=false.
func historicalClipRange(req *sharedpb.CreateClipRequest, now time.Time) (startMs, endMs int64, ok bool) {
	if req.StartUnix == nil || req.GetStartUnix() <= 0 {
		return 0, 0, false
	}
	start := req.GetStartUnix()
	var end int64
	switch req.GetMode() {
	case sharedpb.ClipMode_CLIP_MODE_ABSOLUTE, sharedpb.ClipMode_CLIP_MODE_UNSPECIFIED:
		switch {
		case req.StopUnix != nil:
			end = req.GetStopUnix()
		case req.GetDurationSec() > 0:
			end = start + req.GetDurationSec()
		default:
			return 0, 0, false
		}
	case sharedpb.ClipMode_CLIP_MODE_DURATION:
		if req.GetDurationSec() <= 0 {
			return 0, 0, false
		}
		end = start + req.GetDurationSec()
	default:
		return 0, 0, false
	}
	if end <= start || end > now.Unix() {
		return 0, 0, false
	}
	return start * 1000, end * 1000, true
}

type clipChapterOrigin struct {
	clusterID string
	client    *foghornclient.GRPCClient
}

// resolveHistoricalClipOrigin picks the cell for a historical clip. It returns
// a nil client when the tenant route should serve the clip: no recording of
// the stream lies outside the default cell, or no other cell holds the whole
// range. The default cell then applies its own best-effort coverage. Every
// cell the tenant is entitled to that recorded the stream in the range must
// answer: an unreachable cell, a cell without the lookup, or two cells holding
// the range fail the request before any creation intent exists. The caller's
// cluster_id never takes part.
func (s *CommodoreServer) resolveHistoricalClipOrigin(ctx context.Context, tenantID, streamID, streamInternalName string, startMs, endMs int64) (*foghornclient.GRPCClient, string, error) {
	ctx, cancel := context.WithTimeout(ctx, clipChapterLookupTimeout)
	defer cancel()
	queries := commodoredb.New(s.db)
	origins, err := queries.ListClipChapterOriginClusters(ctx, commodoredb.ListClipChapterOriginClustersParams{
		TenantID:   tenantID,
		StreamID:   streamID,
		RangeStart: time.UnixMilli(startMs).Add(-clipChapterCaptureSkew),
		RangeEnd:   time.UnixMilli(endMs).Add(clipChapterCaptureSkew),
		MaxOrigins: maxClipChapterOrigins + 1,
	})
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Historical clip recording lookup failed")
		return nil, "", status.Error(codes.Unavailable, "historical clip recording lookup failed")
	}
	if len(origins) > maxClipChapterOrigins {
		return nil, "", status.Error(codes.FailedPrecondition, "too many cells recorded this stream in the clip range")
	}
	route, err := s.resolveAdmissionRouteForTenant(ctx, tenantID)
	if err != nil {
		return nil, "", err
	}
	outsideDefault := false
	for _, origin := range origins {
		if origin != route.clusterID {
			outsideDefault = true
			break
		}
	}
	if !outsideDefault {
		return nil, "", nil
	}

	// Resolve every cell before asking any, so an unreachable cell fails the
	// request without partial answers.
	targets := make([]clipChapterOrigin, 0, len(origins))
	for _, origin := range origins {
		if !clipChapterOriginEntitled(route, origin, time.Now()) {
			continue
		}
		client, resolveErr := s.resolveFoghornForCluster(ctx, origin, tenantID)
		if resolveErr != nil {
			s.logger.WithError(resolveErr).WithFields(logrus.Fields{"tenant_id": tenantID, "cluster_id": origin}).
				Warn("Historical clip origin cell is unreachable")
			return nil, "", status.Errorf(codes.Unavailable, "recording cell %s is unreachable", origin)
		}
		targets = append(targets, clipChapterOrigin{clusterID: origin, client: client})
	}

	var selected *clipChapterOrigin
	for i := range targets {
		target := &targets[i]
		holds, lookupErr := s.clipChapterHoldsRange(ctx, target, tenantID, streamID, streamInternalName, startMs, endMs)
		if lookupErr != nil {
			return nil, "", lookupErr
		}
		if !holds {
			continue
		}
		if selected != nil {
			return nil, "", status.Errorf(codes.FailedPrecondition, "recordings on cells %s and %s both hold the clip range", selected.clusterID, target.clusterID)
		}
		selected = target
	}
	if selected == nil {
		return nil, "", nil
	}
	return selected.client, selected.clusterID, nil
}

// clipChapterOriginEntitled reports whether the tenant may still use a cell.
// The tenant's default route cell is always eligible; others need a current
// admission grant.
func clipChapterOriginEntitled(route *clusterRoute, clusterID string, now time.Time) bool {
	if clusterID == route.clusterID {
		return true
	}
	peer := findPeerByClusterID(route.admissionPeers, clusterID)
	if peer == nil {
		return false
	}
	expiry := peer.GetAccessExpiresAt()
	return expiry == nil || expiry.AsTime().After(now)
}

// clipChapterHoldsRange asks one cell for the chapter its CreateClip would cut
// the range from, and accepts it only when that chapter holds the whole range
// without a gap and Commodore registered it under one of this stream's
// recordings originating on that cell.
func (s *CommodoreServer) clipChapterHoldsRange(ctx context.Context, target *clipChapterOrigin, tenantID, streamID, streamInternalName string, startMs, endMs int64) (bool, error) {
	resp, err := target.client.FindClipChapterCoverage(ctx, &foghornpb.FindClipChapterCoverageRequest{
		TenantId:           tenantID,
		StreamInternalName: streamInternalName,
		RangeStartMs:       startMs,
		RangeEndMs:         endMs,
	})
	if err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{"tenant_id": tenantID, "cluster_id": target.clusterID}).
			Warn("Historical clip chapter lookup failed")
		return false, status.Errorf(codes.Unavailable, "chapter lookup on cell %s failed", target.clusterID)
	}
	if resp.GetPlaybackArtifactHash() == "" || resp.GetCoveredStartMs() > startMs || resp.GetCoveredEndMs() < endMs {
		return false, nil
	}
	registered, err := commodoredb.New(s.db).ClipChapterRegisteredAtOrigin(ctx, commodoredb.ClipChapterRegisteredAtOriginParams{
		TenantID:            tenantID,
		StreamID:            streamID,
		DvrHash:             resp.GetDvrArtifactHash(),
		OriginClusterID:     target.clusterID,
		ChapterArtifactHash: resp.GetPlaybackArtifactHash(),
	})
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Historical clip chapter registry lookup failed")
		return false, status.Error(codes.Unavailable, "chapter registry lookup failed")
	}
	return registered, nil
}
