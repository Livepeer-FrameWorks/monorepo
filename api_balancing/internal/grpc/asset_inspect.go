package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const inspectedChapterLimit = 1000

type assetObjectLister interface {
	ListObjectsPage(ctx context.Context, prefix, cursor string) ([]storage.ListedObject, string, error)
	ParseLocalS3URL(url string) (string, error)
}

func (s *FoghornGRPCServer) InspectAsset(ctx context.Context, req *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	if err != nil || !assetKeyComponent(hash) || len(hash) > 32 || len(req.GetChapterId()) > 32 || len(req.GetObjectCursor()) > 4096 {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant, asset identifier or cursor")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	q := foghorndb.New(s.db)
	a, err := q.GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant.String(), ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "asset not found for this tenant on this cell")
	}
	if err != nil {
		return nil, s.assetInspectionError(err)
	}
	report := &foghornpb.InspectAssetResponse{
		TenantId: tenant.String(), ArtifactHash: a.ArtifactHash, ArtifactType: a.ArtifactType,
		StreamId: a.StreamID, StreamInternalName: a.StreamInternalName,
		OriginClusterId: a.OriginClusterID, StorageClusterId: a.StorageClusterID,
		Status: a.Status, SyncStatus: a.SyncStatus, RetentionUntil: optionalTimestamp(a.RetentionUntil),
		OperatorRetainUntil: optionalTimestamp(a.OperatorRetainUntil),
		ActiveObjectKey:     a.ActiveObjectKey, ActiveDtshKey: a.ActiveDtshKey,
		SyncError: a.SyncError, SyncFailureCount: a.FailureCount, LastSyncAttempt: optionalTimestamp(a.LastSyncAttempt),
	}
	if a.SizeBytes.Valid {
		report.SizeBytes = &a.SizeBytes.Int64
	}
	if a.DtshVersion.Valid {
		report.IndexVersion = &a.DtshVersion.Int64
	}
	if req.GetObjectCursor() == "" {
		if err := loadInspectedAssetRelations(ctx, q, report, req.GetChapterId()); err != nil {
			return nil, s.assetInspectionError(err)
		}
	}
	if err := s.inspectAssetObjects(ctx, q, report, a, req.GetObjectCursor()); err != nil {
		return nil, s.assetInspectionError(err)
	}
	if a.Status == "deleted" && req.GetObjectCursor() == "" {
		if err := s.inspectDeletion(ctx, q, report, a); err != nil {
			return nil, s.assetInspectionError(err)
		}
	}
	if a.DurationMs > 0 {
		report.DurationMs = &a.DurationMs
	}
	if req.GetObjectCursor() == "" && report.GetInventoryStatus() == "listed" && a.DtshSynced && a.ActiveDtshKey != "" {
		mediaKey := a.ActiveObjectKey
		if mediaKey == "" {
			mediaKey = a.SyncObjectKey
		}
		end, problem, readErr := inspectStoredIndex(ctx, a.ActiveDtshKey, a.DtshMediaKey, mediaKey, a.DurationMs)
		switch {
		case readErr != nil:
			report.IndexProblem = "stored index could not be read: " + readErr.Error()
		default:
			if end > 0 {
				report.IndexEndMs = &end
			}
			report.IndexProblem = problem
		}
	}
	return report, nil
}

// inspectDeletion reports why and when an asset was deleted, the chapters that
// went with a recording, and whether the recorded objects are still in storage.
func (s *FoghornGRPCServer) inspectDeletion(ctx context.Context, q *foghorndb.Queries, report *foghornpb.InspectAssetResponse, a foghorndb.GetInspectedAssetRow) error {
	report.DeletionCause, report.PurgeVerdict, report.DeletedAt = a.DeletionCause, a.PurgeVerdict, optionalTimestamp(a.UpdatedAt)
	if a.OriginType == "dvr_chapter" {
		report.ArtifactType = "chapter"
	}
	if a.FederatedPointer {
		return nil
	}
	var heads []*foghornpb.InspectedObjectHead
	add := func(hash, backend, role, key string) {
		if key == "" {
			return
		}
		head := &foghornpb.InspectedObjectHead{ArtifactHash: hash, Role: role, Key: key}
		if local := s.localBackendID(); local == "" || backend != local {
			head.Error = "stored on a backend this cell cannot read"
		}
		heads = append(heads, head)
	}
	add(a.ArtifactHash, a.BackendID, "active", report.GetActiveObjectKey())
	add(a.ArtifactHash, a.BackendID, "index", report.GetActiveDtshKey())
	add(a.ArtifactHash, a.BackendID, "original", a.OriginalKey)
	if a.ArtifactType == "dvr" {
		chapters, _, err := s.deletedChaptersOfRecording(ctx, q, report.GetTenantId(), a.ArtifactHash, a.StreamInternalName)
		if err != nil {
			return err
		}
		for _, chapter := range chapters {
			if len(report.Chapters) >= inspectedChapterLimit {
				report.ChaptersTruncated = true
				break
			}
			report.Chapters = append(report.Chapters, &foghornpb.InspectedChapter{
				ChapterId: chapter.proof.ChapterID, PlaybackArtifactHash: chapter.row.ArtifactHash, State: "deleted",
				StartMs: chapter.proof.StartMs, EndMs: chapter.proof.EndMs,
			})
			add(chapter.row.ArtifactHash, chapter.row.BackendID, "active", chapter.row.ActiveObjectKey)
			add(chapter.row.ArtifactHash, chapter.row.BackendID, "index", chapter.row.ActiveDtshKey)
		}
	}
	s.headObjects(ctx, heads)
	report.ObjectHeads = heads
	return nil
}

// headObjects looks each object without a recorded error up in storage.
func (s *FoghornGRPCServer) headObjects(ctx context.Context, heads []*foghornpb.InspectedObjectHead) {
	var lookups sync.WaitGroup
	slots := make(chan struct{}, 16)
	for _, head := range heads {
		if head.Error != "" {
			continue
		}
		slots <- struct{}{}
		lookups.Go(func() {
			defer func() { <-slots }()
			exists, size, _, err := s.s3Client.HeadObjectInfo(ctx, head.Key)
			if err != nil {
				head.Error = err.Error()
				return
			}
			head.Exists, head.SizeBytes = exists, size
		})
	}
	lookups.Wait()
}

// inspectStoredIndex reads a stored index for asset inspection.
var inspectStoredIndex = control.StoredIndexProblem

// inspectOnlineNodeIDs lists the nodes that heartbeat to Foghorn now.
var inspectOnlineNodeIDs = control.ArtifactDeleteFanOutNodeIDs

func loadInspectedAssetRelations(ctx context.Context, q *foghorndb.Queries, report *foghornpb.InspectAssetResponse, chapterID string) error {
	tenant, hash := report.GetTenantId(), report.GetArtifactHash()
	nodes, err := q.ListInspectedAssetNodes(ctx, foghorndb.ListInspectedAssetNodesParams{TenantID: tenant, ArtifactHash: hash})
	if err != nil {
		return err
	}
	chapters, err := q.ListInspectedChapters(ctx, foghorndb.ListInspectedChaptersParams{TenantID: tenant, ArtifactHash: hash, ChapterID: chapterID})
	if err != nil {
		return err
	}
	report.CachedNodes = nodes
	restore, err := q.GetInspectedAssetRestore(ctx, foghorndb.GetInspectedAssetRestoreParams{TenantID: tenant, ArtifactHash: hash})
	switch {
	case err == nil:
		report.OperatorRestore = &foghornpb.InspectedRestore{
			CommittedAt: timestamppb.New(restore.CommittedAt), OperatorId: restore.OperatorID,
			RestoredDurationMs: restore.RestoredDurationMs, ReplacedDurationMs: restore.ReplacedDurationMs, SizeBytes: restore.SourceSizeBytes,
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	copies, err := q.ListInspectedAssetNodeCopies(ctx, foghorndb.ListInspectedAssetNodeCopiesParams{TenantID: tenant, ArtifactHash: hash})
	if err != nil {
		return err
	}
	for _, c := range copies {
		report.NodeCopies = append(report.NodeCopies, &foghornpb.InspectedNodeCopy{NodeId: c.NodeID, SizeBytes: c.SizeBytes, Complete: c.IsComplete})
	}
	caches, err := q.ListInspectedRelayCaches(ctx, foghorndb.ListInspectedRelayCachesParams{TenantID: tenant, ArtifactHash: hash})
	if err != nil {
		return err
	}
	for _, c := range caches {
		report.RelayCaches = append(report.RelayCaches, &foghornpb.InspectedRelayCache{
			NodeId: c.NodeID, TotalSizeBytes: c.TotalSizeBytes, CachedBytes: c.CachedBytes, ReportedAt: timestamppb.New(c.ReportedAt),
		})
	}
	drops, err := q.ListInspectedReplacedCopyDrops(ctx, foghorndb.ListInspectedReplacedCopyDropsParams{TenantID: tenant, ArtifactHash: hash})
	if err != nil {
		return err
	}
	online := map[string]bool{}
	if len(drops) > 0 {
		for _, id := range inspectOnlineNodeIDs() {
			online[id] = true
		}
	}
	for _, d := range drops {
		drop := &foghornpb.InspectedVersionDrop{
			NodeId: d.NodeID, CurrentSizeBytes: d.CurrentSizeBytes, Outcome: d.Outcome, Reason: d.Reason, TellCount: d.TellCount,
			ToldAt: timestamppb.New(d.ToldAt), HeldSizeBytes: d.HeldSizeBytes, RelayCacheBytes: d.RelayCacheBytes, NodeOnline: online[d.NodeID],
		}
		if d.AnsweredAt.Valid {
			drop.AnsweredAt = timestamppb.New(d.AnsweredAt.Time)
		}
		report.VersionDrops = append(report.VersionDrops, drop)
	}
	if report.ArtifactType == "dvr" {
		report.DvrHash = hash
	}
	if len(chapters) > inspectedChapterLimit {
		report.ChaptersTruncated = true
		chapters = chapters[:inspectedChapterLimit]
	}
	for _, chapter := range chapters {
		if report.ArtifactType != "dvr" {
			report.ArtifactType = "chapter"
			report.DvrHash = chapter.DvrHash
		}
		report.Chapters = append(report.Chapters, &foghornpb.InspectedChapter{
			ChapterId: chapter.ChapterID, PlaybackId: chapter.PlaybackID, PlaybackArtifactHash: chapter.PlaybackArtifactHash,
			State: chapter.State, StartMs: chapter.StartMs, EndMs: chapter.EndMs,
		})
	}
	return nil
}

func (s *FoghornGRPCServer) inspectAssetObjects(ctx context.Context, q *foghorndb.Queries, report *foghornpb.InspectAssetResponse, a foghorndb.GetInspectedAssetRow, cursor string) error {
	lister, ok := s.s3Client.(assetObjectLister)
	localBackend := s.localBackendID()
	switch {
	case a.FederatedPointer && !a.DurableBackendLocal:
		report.InventoryStatus = "remote"
	case a.BackendID == "" && a.S3Url == "" && !a.DurableBackendLocal:
		report.InventoryStatus = "local_only"
	case !ok || localBackend == "" || a.BackendID != localBackend:
		report.InventoryStatus = "backend_unknown"
	default:
		report.InventoryStatus = "listed"
	}
	if report.InventoryStatus != "listed" {
		return nil
	}
	populateInspectedStoragePointers(report, a, lister)
	prefix := inspectedAssetPrefix(report.GetTenantId(), a)
	if prefix == "" || !inspectedKeysWithinPrefix(prefix, report.GetActiveObjectKey(), report.GetActiveDtshKey(), a.OriginalKey, a.SyncObjectKey) {
		report.InventoryStatus = "unsupported_prefix"
		return nil
	}
	report.ObjectPrefix = prefix
	objects, next, err := lister.ListObjectsPage(ctx, prefix, cursor)
	if err != nil {
		return err
	}
	roles, err := inspectedTrackedRoles(ctx, q, report, a, objects)
	if err != nil {
		return err
	}
	for _, object := range objects {
		item := &foghornpb.InspectedStorageObject{Key: object.Key, SizeBytes: object.SizeBytes, Role: inspectedObjectRole(object.Key, a, report, roles)}
		if !object.LastModified.IsZero() {
			item.ModifiedAt = timestamppb.New(object.LastModified)
		}
		report.Objects = append(report.Objects, item)
	}
	report.NextObjectCursor = next
	return nil
}

func populateInspectedStoragePointers(report *foghornpb.InspectAssetResponse, a foghorndb.GetInspectedAssetRow, lister assetObjectLister) {
	if report.ActiveObjectKey == "" && a.ArtifactType != "dvr" && a.S3Url != "" {
		key, err := lister.ParseLocalS3URL(a.S3Url)
		if err == nil {
			report.ActiveObjectKey = key
		}
	}
	if report.ActiveObjectKey == "" && a.SyncStatus == "synced" {
		report.ActiveObjectKey = a.VodKey
	}
	if report.ActiveDtshKey == "" && report.ActiveObjectKey != "" && a.DtshSynced {
		report.ActiveDtshKey = report.ActiveObjectKey + ".dtsh"
	}
}

func inspectedKeysWithinPrefix(prefix string, keys ...string) bool {
	for _, key := range keys {
		if key != "" && !strings.HasPrefix(key, prefix) {
			return false
		}
	}
	return true
}

func inspectedTrackedRoles(ctx context.Context, q *foghorndb.Queries, report *foghornpb.InspectAssetResponse, a foghorndb.GetInspectedAssetRow, objects []storage.ListedObject) (map[string]string, error) {
	roles := make(map[string]string)
	if len(objects) == 0 {
		return roles, nil
	}
	keys := make([]string, 0, len(objects))
	for _, object := range objects {
		keys = append(keys, object.Key)
	}
	tracked, err := q.ListInspectedTrackedObjects(ctx, foghorndb.ListInspectedTrackedObjectsParams{
		TenantID: report.GetTenantId(), ArtifactHash: a.ArtifactHash, ObjectKeys: keys, BackendID: a.BackendID,
	})
	if err != nil {
		return nil, err
	}
	for _, entry := range tracked {
		if roles[entry.ObjectKey] != "in_flight" {
			roles[entry.ObjectKey] = entry.Role
		}
	}
	return roles, nil
}

func assetKeyComponent(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00\r\n")
}

func inspectedAssetPrefix(tenant string, a foghorndb.GetInspectedAssetRow) string {
	if !assetKeyComponent(a.ArtifactHash) {
		return ""
	}
	switch a.ArtifactType {
	case "clip", "dvr":
		if !assetKeyComponent(a.StreamInternalName) {
			return ""
		}
		if a.ArtifactType == "dvr" {
			return artifacts.BuildDVRS3Key(tenant, a.StreamInternalName, a.ArtifactHash) + "/"
		}
		return artifacts.BuildClipS3Key(tenant, a.StreamInternalName, a.ArtifactHash, "")
	case "vod", "chapter":
		return "vod/" + tenant + "/" + a.ArtifactHash + "/"
	default:
		return ""
	}
}

func inspectedObjectRole(key string, a foghorndb.GetInspectedAssetRow, report *foghornpb.InspectAssetResponse, tracked map[string]string) string {
	switch key {
	case report.GetActiveObjectKey():
		return "active"
	case report.GetActiveDtshKey():
		return "index"
	case a.OriginalKey:
		return "original"
	case a.SyncObjectKey, a.VodKey:
		return "pending"
	}
	if a.SyncObjectKey != "" {
		if a.SyncRequestID != "" && key == control.FreezePublishKey(a.SyncObjectKey, a.SyncRequestID) {
			return "in_flight"
		}
		for _, attempt := range []string{a.SyncRequestID, a.DtshSyncRequestID} {
			if attempt != "" && key == control.FreezePublishDtshKey(a.SyncObjectKey, attempt) {
				return "in_flight"
			}
		}
	}
	if role := tracked[key]; role != "" {
		return role
	}
	if a.ArtifactType == "dvr" {
		// A recording's segments are tracked independently of the artifact's media pointer.
		return "unclassified"
	}
	if _, attempt, ok := strings.Cut(key, ".staging."); ok && assetKeyComponent(attempt) {
		return "staging"
	}
	if _, attempt, ok := strings.Cut(key, ".att-"); ok && assetKeyComponent(attempt) {
		return "orphan"
	}
	return "unclassified"
}

func (s *FoghornGRPCServer) assetInspectionError(err error) error {
	s.logger.WithError(err).Error("Asset inspection failed")
	return status.Error(codes.Internal, "could not read asset inventory")
}
