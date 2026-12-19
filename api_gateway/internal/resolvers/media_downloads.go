package resolvers

import (
	"context"
	"fmt"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// allowDownloadGrant charges one grant against the tenant's download limit in
// this gateway process. Original and media downloads share it, as they share
// Commodore's database bucket.
func allowDownloadGrant(ctx context.Context) bool {
	originalDownloads.once.Do(func() {
		originalDownloads.limiter = middleware.NewRateLimiter(middleware.RateLimitConfig{BurstIsCapacity: true})
	})
	allowed, _, _ := originalDownloads.limiter.Allow("download:"+ctxkeys.GetTenantID(ctx), originalDownloadRate, originalDownloadBurst)
	return allowed
}

// mediaDownloadIdentifier accepts a clip or VOD global ID (chapters are VOD
// assets), or a raw artifact hash or chapter playback ID that Commodore
// resolves within the tenant.
func mediaDownloadIdentifier(id string) (string, bool) {
	typ, raw, ok := globalid.Decode(id)
	if !ok {
		return id, id != ""
	}
	if typ != globalid.TypeClip && typ != globalid.TypeVodAsset {
		return "", false
	}
	return raw, raw != ""
}

func (r *Resolver) DoCreateMediaDownload(ctx context.Context, id string) (model.CreateMediaDownloadResult, error) {
	if err := middleware.RequirePermission(ctx, "streams:read"); err != nil {
		return nil, err
	}
	identifier, ok := mediaDownloadIdentifier(id)
	if !ok {
		return &model.ValidationError{Message: "Invalid media ID", Field: strPtr("id")}, nil
	}
	if !allowDownloadGrant(ctx) {
		return &model.ValidationError{Message: "Too many download requests; try again shortly"}, nil
	}
	if middleware.IsDemoMode(ctx) {
		return &model.ValidationError{Message: "Downloads are unavailable in the demo"}, nil
	}
	resp, err := r.Clients.Commodore.CreateMediaDownload(ctx, &sharedpb.CreateMediaDownloadRequest{ArtifactHash: identifier})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			return &model.NotFoundError{Message: "Media not found"}, nil
		case codes.FailedPrecondition, codes.ResourceExhausted, codes.InvalidArgument:
			return &model.ValidationError{Message: status.Convert(err).Message()}, nil
		}
		return nil, fmt.Errorf("download media: %w", err)
	}
	return &model.MediaDownload{URL: resp.GetUrl(), ExpiresAt: resp.GetExpiresAt().AsTime(), SizeBytes: float64(resp.GetSizeBytes()), Filename: resp.GetFilename()}, nil
}
