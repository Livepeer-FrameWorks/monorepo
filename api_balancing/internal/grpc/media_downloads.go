package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const mediaDownloadExpiry = 15 * time.Minute

type assetDownload struct {
	url          string
	expiresAt    time.Time
	sizeBytes    int64
	filename     string
	artifactType string
}

// issueAssetDownload signs an attachment download of the active object of a
// ready, synced clip, chapter, or VOD that this cell's backend stores. Owner
// downloads also refuse media past its retention unless an operator holds it;
// operator shares exist to serve such holds.
func (s *FoghornGRPCServer) issueAssetDownload(ctx context.Context, tenant, hash string, name *sharedpb.MediaDownloadName, validFor time.Duration, enforceRetention bool) (assetDownload, error) {
	lister, listOK := s.s3Client.(assetObjectLister)
	signer, signOK := s.s3Client.(originalPresigner)
	if s.db == nil || !listOK || !signOK {
		return assetDownload{}, status.Error(codes.Unavailable, "media storage unavailable")
	}
	asset, err := foghorndb.New(s.db).GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant, ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return assetDownload{}, status.Error(codes.NotFound, "media not found")
	}
	if err != nil {
		return assetDownload{}, s.assetInspectionError(err)
	}
	if refusal := downloadRefusal(asset, enforceRetention, time.Now()); refusal != "" {
		return assetDownload{}, status.Error(codes.FailedPrecondition, refusal)
	}
	if err = requireOriginalBackend(asset.BackendID, s.localBackendID()); err != nil {
		return assetDownload{}, status.Error(codes.FailedPrecondition, "media storage backend mismatch")
	}
	info := &foghornpb.InspectAssetResponse{ActiveObjectKey: asset.ActiveObjectKey}
	populateInspectedStoragePointers(info, asset, lister)
	key := info.GetActiveObjectKey()
	prefix := inspectedAssetPrefix(tenant, asset)
	if relative, within := strings.CutPrefix(key, prefix); prefix == "" || !within || !assetKeyComponent(relative) {
		return assetDownload{}, status.Error(codes.FailedPrecondition, "no verified media object for this asset")
	}
	exists, size, _, err := s.s3Client.HeadObjectInfo(ctx, key)
	if err != nil {
		return assetDownload{}, status.Error(codes.Unavailable, "could not verify media object")
	}
	if !exists || size <= 0 {
		return assetDownload{}, status.Error(codes.FailedPrecondition, "active media object is missing or empty")
	}
	var startsAt, endsAt time.Time
	if ts := name.GetStartsAt(); ts != nil {
		startsAt = ts.AsTime()
	}
	if ts := name.GetEndsAt(); ts != nil {
		endsAt = ts.AsTime()
	}
	if asset.ArtifactType == "chapter" {
		startsAt, endsAt = s.chapterDownloadSpan(ctx, tenant, hash)
	}
	filename := artifacts.DownloadFilename(asset.ArtifactType, name.GetTitle(), startsAt, endsAt, key)
	expiresAt := time.Now().Add(validFor)
	url, err := signer.GeneratePresignedGETAttachment(ctx, key, filename, validFor)
	if err != nil {
		return assetDownload{}, status.Error(codes.Unavailable, "could not issue media download")
	}
	return assetDownload{url: url, expiresAt: expiresAt, sizeBytes: size, filename: filename, artifactType: asset.ArtifactType}, nil
}

func downloadRefusal(asset foghorndb.GetInspectedAssetRow, enforceRetention bool, now time.Time) string {
	switch asset.ArtifactType {
	case "clip", "chapter", "vod":
	default:
		return "Only clips, recording chapters, and videos can be downloaded"
	}
	switch asset.Status {
	case "ready":
	case "deleted":
		return "This media was deleted"
	case "failed", "aborted":
		return "This media failed and has no file to download"
	default:
		return "This media is still being processed; try again once it is ready"
	}
	if enforceRetention && asset.RetentionUntil.Valid && !asset.RetentionUntil.Time.After(now) &&
		(!asset.OperatorRetainUntil.Valid || !asset.OperatorRetainUntil.Time.After(now)) {
		return "This media has expired"
	}
	if asset.FederatedPointer {
		return "This media is stored on another cell"
	}
	if asset.SyncStatus != "synced" {
		return "This media is still being saved to storage; try again shortly"
	}
	return ""
}

// chapterDownloadSpan reads the recorded span the chapter's playback shows,
// preferring the measured media bounds as the chapter list does. A missing
// span names the file without a date.
func (s *FoghornGRPCServer) chapterDownloadSpan(ctx context.Context, tenant, hash string) (time.Time, time.Time) {
	row, err := foghorndb.New(s.db).GetChapterDownloadSpan(ctx, foghorndb.GetChapterDownloadSpanParams{ArtifactHash: hash, TenantID: tenant})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).Warn("Read chapter span for download name failed")
		}
		return time.Time{}, time.Time{}
	}
	startMs, endMs := row.StartMs, row.EndMs
	if row.ActualMediaStartMs.Valid && row.ActualMediaStartMs.Int64 > 0 {
		startMs = row.ActualMediaStartMs.Int64
	}
	if row.ActualMediaEndMs.Valid && row.ActualMediaEndMs.Int64 > startMs {
		endMs = row.ActualMediaEndMs.Int64
	}
	return time.UnixMilli(startMs), time.UnixMilli(endMs)
}

// CreateMediaDownload serves Commodore's owner download after Commodore proved
// tenant ownership and charged the tenant's download limit.
func (s *FoghornGRPCServer) CreateMediaDownload(ctx context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
	tenant, hash := req.GetTenantId(), req.GetArtifactHash()
	if tenant == "" || len(hash) > 32 || !assetKeyComponent(hash) {
		return nil, status.Error(codes.InvalidArgument, "tenant and artifact are required")
	}
	grant, err := s.issueAssetDownload(ctx, tenant, hash, req.GetName(), mediaDownloadExpiry, true)
	if err != nil {
		return nil, err
	}
	return &sharedpb.CreateMediaDownloadResponse{
		Url: grant.url, ExpiresAt: timestamppb.New(grant.expiresAt), SizeBytes: grant.sizeBytes,
		Filename: grant.filename, ArtifactType: grant.artifactType,
	}, nil
}
