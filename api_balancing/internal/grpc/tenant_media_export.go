package grpc

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const tenantExportGrantLifetime = 2 * time.Hour

type tenantMediaExportStore interface {
	ListExportObjectsPage(ctx context.Context, prefix, cursor string) ([]storage.ListedObject, string, error)
	PresignExportObject(ctx context.Context, object storage.ListedObject, expiry time.Duration) (string, error)
}

type tenantMediaExportCursor struct {
	AssetKey string `json:"asset_key,omitempty"`
	Storage  string `json:"storage,omitempty"`
}

func (s *FoghornGRPCServer) ListTenantMediaExport(ctx context.Context, req *foghornpb.ListTenantMediaExportRequest) (*foghornpb.ListTenantMediaExportResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	namespace := req.GetNamespace()
	switch namespace {
	case "vod", "clips", "dvr", "thumbnails":
	default:
		return nil, status.Error(codes.InvalidArgument, "unknown media namespace")
	}
	cursor, err := parseTenantMediaExportCursor(req.GetCursor(), namespace)
	if err != nil {
		return nil, err
	}
	store, ok := s.s3Client.(tenantMediaExportStore)
	backend := s.localBackendID()
	if !ok || backend == "" {
		return nil, status.Error(codes.FailedPrecondition, "no durable media storage on this cell")
	}
	response := &foghornpb.ListTenantMediaExportResponse{BackendId: backend}
	prefix := namespace + "/" + tenant.String() + "/"
	if namespace == "thumbnails" {
		if s.db == nil {
			return nil, status.Error(codes.Unavailable, "database not configured")
		}
		key, keyErr := foghorndb.New(s.db).NextTenantThumbnailExportKey(ctx, foghorndb.NextTenantThumbnailExportKeyParams{
			TenantID: tenant.String(), AfterKey: cursor.AssetKey, Inclusive: cursor.Storage != "",
		})
		if errors.Is(keyErr, sql.ErrNoRows) {
			return response, nil
		}
		if keyErr != nil || !assetKeyComponent(key) {
			return nil, status.Error(codes.Internal, "could not determine tenant thumbnail ownership")
		}
		if cursor.AssetKey != key {
			cursor.Storage = ""
		}
		cursor.AssetKey = key
		prefix = namespace + "/" + key + "/"
	}

	objects, next, err := store.ListExportObjectsPage(ctx, prefix, cursor.Storage)
	if err != nil {
		s.logger.WithError(err).Error("Tenant media export listing failed")
		return nil, status.Error(codes.Unavailable, "could not list media objects")
	}
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, prefix) || object.SizeBytes < 0 {
			return nil, status.Error(codes.Internal, "storage returned invalid media metadata")
		}
		url, signErr := store.PresignExportObject(ctx, object, tenantExportGrantLifetime)
		if signErr != nil {
			return nil, status.Error(codes.Unavailable, "could not grant media download")
		}
		item := &foghornpb.TenantMediaExportObject{Key: object.Key, SizeBytes: object.SizeBytes, Etag: object.ETag, DownloadUrl: url}
		if !object.LastModified.IsZero() {
			item.ModifiedAt = timestamppb.New(object.LastModified)
		}
		response.Objects = append(response.Objects, item)
	}
	if cursor.AssetKey != "" || next != "" {
		cursor.Storage = next
		encoded, err := json.Marshal(cursor)
		if err != nil {
			return nil, status.Error(codes.Internal, "could not encode media cursor")
		}
		response.NextCursor = base64.RawURLEncoding.EncodeToString(encoded)
	}
	if len(response.Objects) > 0 {
		s.logger.WithFields(logging.Fields{
			"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": tenant.String(),
			"backend_id": backend, "namespace": namespace, "objects": len(response.Objects),
		}).Info("Operator granted tenant media downloads")
	}
	return response, nil
}

func parseTenantMediaExportCursor(raw, namespace string) (tenantMediaExportCursor, error) {
	var cursor tenantMediaExportCursor
	if raw == "" {
		return cursor, nil
	}
	if len(raw) > 8192 {
		return cursor, status.Error(codes.InvalidArgument, "media cursor is too long")
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(payload, &cursor) != nil ||
		(namespace == "thumbnails" && !assetKeyComponent(cursor.AssetKey)) ||
		(namespace != "thumbnails" && (cursor.AssetKey != "" || cursor.Storage == "")) {
		return cursor, status.Error(codes.InvalidArgument, "invalid media cursor")
	}
	return cursor, nil
}
