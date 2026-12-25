package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const storageReclaimMinAge = 24 * time.Hour

type auditedAssetKey struct{ tenant, hash string }

type storageAuditStore interface {
	assetObjectLister
	ListExportObjectsPage(ctx context.Context, prefix, cursor string) ([]storage.ListedObject, string, error)
}

func (s *FoghornGRPCServer) AuditStorageAttempts(ctx context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	if req.GetRecords() {
		return s.auditStorageRecords(ctx, req)
	}
	namespace, tenant := req.GetNamespace(), req.GetTenantId()
	if (namespace != "vod" && namespace != "clips") || len(req.GetCursor()) > 8192 {
		return nil, status.Error(codes.InvalidArgument, "invalid storage namespace or cursor")
	}
	prefix := namespace + "/"
	if tenant != "" {
		parsed, err := uuid.Parse(tenant)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
		}
		prefix += parsed.String() + "/"
	}
	store, ok := s.s3Client.(storageAuditStore)
	backend := s.localBackendID()
	if !ok || backend == "" {
		return nil, status.Error(codes.FailedPrecondition, "no durable media storage on this cell")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	objects, next, err := store.ListExportObjectsPage(ctx, prefix, req.GetCursor())
	if err != nil {
		s.logger.WithError(err).Error("Storage audit listing failed")
		return nil, status.Error(codes.Unavailable, "could not list media objects")
	}
	response := &foghornpb.AuditStorageAttemptsResponse{BackendId: backend, NextCursor: next, ScannedObjects: int32(len(objects))}
	byAsset := make(map[auditedAssetKey][]storage.ListedObject)
	var orderedAssets []auditedAssetKey
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, prefix) {
			return nil, status.Error(codes.Internal, "storage returned an object outside the audit prefix")
		}
		key, attempt := storageAuditAssetKey(object.Key)
		if !attempt {
			continue
		}
		if len(byAsset[key]) == 0 {
			orderedAssets = append(orderedAssets, key)
		}
		byAsset[key] = append(byAsset[key], object)
	}
	for _, key := range orderedAssets {
		items, auditErr := s.auditArtifactAttempts(ctx, store, backend, key, byAsset[key], req.GetReclaim())
		if auditErr != nil {
			s.logger.WithError(auditErr).Error("Storage attempt audit failed")
			return nil, status.Error(codes.Internal, "could not classify storage attempts")
		}
		response.Attempts = append(response.Attempts, items...)
	}
	return response, nil
}

func storageAuditAssetKey(key string) (auditedAssetKey, bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 4 {
		return auditedAssetKey{}, false
	}
	file, attempt, ok := strings.Cut(parts[3], ".att-")
	if !ok || !assetKeyComponent(attempt) || !strings.Contains(file, ".") {
		return auditedAssetKey{}, false
	}
	tenant, err := uuid.Parse(parts[1])
	if err != nil || tenant.String() != parts[1] {
		return auditedAssetKey{}, false
	}
	hash := parts[2]
	if parts[0] == "clips" {
		hash, _, _ = strings.Cut(file, ".")
	}
	return auditedAssetKey{tenant.String(), hash}, len(hash) <= 32 && assetKeyComponent(hash)
}

func (s *FoghornGRPCServer) auditArtifactAttempts(ctx context.Context, store assetObjectLister, backend string, key auditedAssetKey, objects []storage.ListedObject, reclaim bool) ([]*foghornpb.AuditedStorageAttempt, error) {
	if !reclaim {
		return classifyStorageAttempts(ctx, foghorndb.New(s.db), store, backend, key, objects)
	}
	var items []*foghornpb.AuditedStorageAttempt
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		_, lockErr := q.LockOperatorStorageAuditArtifact(ctx, foghorndb.LockOperatorStorageAuditArtifactParams{
			TenantID: key.tenant, ArtifactHash: key.hash, BackendID: backend,
		})
		if lockErr != nil && !errors.Is(lockErr, sql.ErrNoRows) {
			return lockErr
		}
		var classifyErr error
		items, classifyErr = classifyStorageAttempts(ctx, q, store, backend, key, objects)
		if classifyErr != nil || lockErr != nil {
			return classifyErr
		}
		cutoff := time.Now().Add(-storageReclaimMinAge)
		for _, item := range items {
			object := item.GetObject()
			if object.GetRole() != "orphan" || object.GetModifiedAt() == nil || !object.GetModifiedAt().AsTime().Before(cutoff) {
				continue
			}
			inserted, enqueueErr := q.EnqueueOperatorStorageReclaim(ctx, foghorndb.EnqueueOperatorStorageReclaimParams{ObjectKey: object.GetKey(), BackendID: backend})
			if enqueueErr != nil {
				return enqueueErr
			}
			if inserted > 0 {
				object.Role = "enqueued"
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if object := item.GetObject(); object.GetRole() == "enqueued" {
			s.logger.WithFields(logging.Fields{"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": key.tenant,
				"artifact_hash": key.hash, "backend_id": backend, "object_key": object.GetKey()}).Info("Operator enqueued an unreferenced media attempt for cleanup")
		}
	}
	return items, nil
}

func classifyStorageAttempts(ctx context.Context, q *foghorndb.Queries, store assetObjectLister, backend string, key auditedAssetKey, objects []storage.ListedObject) ([]*foghornpb.AuditedStorageAttempt, error) {
	asset, err := q.GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: key.tenant, ArtifactHash: key.hash})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	report := &foghornpb.InspectAssetResponse{TenantId: key.tenant, ActiveObjectKey: asset.ActiveObjectKey, ActiveDtshKey: asset.ActiveDtshKey}
	prefix := ""
	var recordedURLKey string
	var tracked map[string]string
	if err == nil && asset.BackendID == backend && !asset.FederatedPointer {
		if asset.S3Url != "" {
			recordedURLKey, err = store.ParseLocalS3URL(asset.S3Url)
		}
		if err == nil {
			populateInspectedStoragePointers(report, asset, store)
			prefix = inspectedAssetPrefix(key.tenant, asset)
		}
		if prefix != "" {
			tracked, err = inspectedTrackedRoles(ctx, q, report, asset, objects)
			if err != nil {
				return nil, err
			}
		}
	}
	var result []*foghornpb.AuditedStorageAttempt
	for _, object := range objects {
		if recordedURLKey != "" && (object.Key == recordedURLKey || object.Key == recordedURLKey+".dtsh") {
			continue
		}
		role := "unattributed"
		if prefix != "" && strings.HasPrefix(object.Key, prefix) {
			role = inspectedObjectRole(object.Key, asset, report, tracked)
			// A key that predates the publication ledger can have incomplete
			// provenance. Keep it while any upload or index attempt is live.
			if role == "orphan" && (asset.SyncRequestID != "" || asset.DtshSyncRequestID != "") {
				role = "in_flight"
			}
		}
		if role == "orphan" || role == "unattributed" || role == "queued" {
			item := &foghornpb.InspectedStorageObject{Key: object.Key, Role: role, SizeBytes: object.SizeBytes}
			if !object.LastModified.IsZero() {
				item.ModifiedAt = timestamppb.New(object.LastModified)
			}
			result = append(result, &foghornpb.AuditedStorageAttempt{TenantId: key.tenant, ArtifactHash: key.hash, Object: item})
		}
	}
	return result, nil
}
