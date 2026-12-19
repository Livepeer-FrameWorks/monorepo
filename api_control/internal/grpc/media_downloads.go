package grpc

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"
	"unicode"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// consumeDownloadGrant takes one grant from the tenant's download bucket, which
// original and media downloads share across every gateway and Commodore replica.
// Three-second spacing with twelve seconds of debt allows a burst of five.
func (s *CommodoreServer) consumeDownloadGrant(ctx context.Context, tenantID, exhausted string) error {
	err := database.RetryPostgres(ctx, 5, 10*time.Millisecond, func() error {
		_, consumeErr := commodoredb.New(s.db).ConsumeVodOriginalDownloadGrant(ctx, commodoredb.ConsumeVodOriginalDownloadGrantParams{
			TenantID: tenantID, IntervalSeconds: 3, BurstSeconds: 12,
		})
		return consumeErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.ResourceExhausted, exhausted)
	} else if err != nil {
		return status.Error(codes.Unavailable, "download admission unavailable")
	}
	return nil
}

// mediaDownloadName derives the filename inputs from the catalog. A chapter's
// span is filled in by its owning Foghorn, which holds the chapter ledger.
func mediaDownloadName(row commodoredb.ResolveMediaDownloadTargetRow) *sharedpb.MediaDownloadName {
	name := &sharedpb.MediaDownloadName{}
	switch row.Kind {
	case "clip":
		name.Title = firstNonEmptyString(row.Title, row.StreamTitle)
		if row.StartsAtMs > 0 {
			name.StartsAt = timestamppb.New(time.UnixMilli(row.StartsAtMs))
			if row.DurationMs > 0 {
				name.EndsAt = timestamppb.New(time.UnixMilli(row.StartsAtMs + row.DurationMs))
			}
		}
	case "chapter":
		name.Title = row.StreamTitle
	default:
		name.Title = firstNonEmptyString(row.Title, strings.TrimSuffix(row.Filename, path.Ext(row.Filename)), row.StreamTitle)
	}
	return name
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func (s *CommodoreServer) CreateMediaDownload(ctx context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetTenantId() != "" && req.GetTenantId() != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	identifier := strings.TrimSpace(req.GetArtifactHash())
	if identifier == "" || len(identifier) > 64 || strings.ContainsFunc(identifier, unicode.IsControl) {
		return nil, status.Error(codes.InvalidArgument, "media id is required")
	}
	var row commodoredb.ResolveMediaDownloadTargetRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		row, queryErr = commodoredb.New(s.db).ResolveMediaDownloadTarget(ctx, commodoredb.ResolveMediaDownloadTargetParams{Identifier: identifier, TenantID: tenantID})
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "media not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "media lookup failed")
	}
	if err = s.consumeDownloadGrant(ctx, tenantID, "Too many download requests; try again shortly"); err != nil {
		return nil, err
	}
	client, err := s.resolveFoghornForArtifact(ctx, tenantID, row.OriginClusterID)
	if err != nil {
		return nil, err
	}
	resp, err := client.CreateMediaDownload(ctx, &sharedpb.CreateMediaDownloadRequest{
		TenantId: tenantID, ArtifactHash: row.ArtifactHash, Actor: s.requestActor(ctx), Name: mediaDownloadName(row),
	})
	if err != nil {
		return nil, err
	}
	// A chapter is a VOD asset in the catalog, so its event carries the VOD artifact type.
	target := &assetRetentionTarget{hash: row.ArtifactHash, originClusterID: row.OriginClusterID, artifactType: row.Kind}
	if row.Kind == "chapter" {
		target.artifactType = "vod"
	}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		return s.enqueueEventTx(ctx, tx, s.buildRetentionArtifactEvent("media.download_issued", tenantID, ctxkeys.GetUserID(ctx), target, time.Time{}, true), nil)
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "record media download failed")
	}
	return resp, nil
}
