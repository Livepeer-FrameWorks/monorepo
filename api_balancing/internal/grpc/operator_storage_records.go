package grpc

import (
	"context"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/storage"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Record classes of the records audit, from the Foghorn rows of the asset an object belongs to.
const (
	storageRecordLive          = "live"
	storageRecordDeleted       = "deleted_awaiting_purge"
	storageRecordTombstone     = "catalog_tombstone"
	storageRecordNone          = "no_record"
	storageRecordRetained      = "retained"
	storageRecordInProgress    = "in_progress"
	storageRecordUnattributed  = "unattributed"
	storageThumbnailsNamespace = "thumbnails"
)

// storageRecordInProgressStatuses are the artifact statuses of an upload, processing run or recording that has not
// finished: VOD and clip requested..processing, DVR requested..finalizing.
var storageRecordInProgressStatuses = map[string]bool{
	"requested": true, "queued": true, "uploading": true, "completing": true, "processing": true,
	"starting": true, "recording": true, "finalizing": true,
}

// auditStorageRecords lists one page of dvr/, thumbnails/ or vod/ objects and reports them per asset with the
// asset's Foghorn record. vod/ .att- attempts are left to the attempt audit. A dry run reads only and lists, for each
// vod or thumbnails asset without a record, what a records reclaim would remove; a reclaim enqueues only the keys it
// names (reclaimStorageRecords).
func (s *FoghornGRPCServer) auditStorageRecords(ctx context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
	namespace, tenant := req.GetNamespace(), req.GetTenantId()
	if (namespace != "dvr" && namespace != storageThumbnailsNamespace && namespace != "vod") || len(req.GetCursor()) > 8192 {
		return nil, status.Error(codes.InvalidArgument, "invalid storage namespace or cursor")
	}
	if req.GetReclaim() != (len(req.GetReclaimKeys()) > 0) {
		return nil, status.Error(codes.InvalidArgument, "a records reclaim names the keys its dry run listed, and only a reclaim names keys")
	}
	if tenant != "" {
		parsed, err := uuid.Parse(tenant)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
		}
		tenant = parsed.String()
	}
	prefix := namespace + "/"
	if tenant != "" && namespace != storageThumbnailsNamespace {
		prefix += tenant + "/"
	}
	store, ok := s.s3Client.(storageAuditStore)
	backend := s.localBackendID()
	if !ok || backend == "" {
		return nil, status.Error(codes.FailedPrecondition, "no durable media storage on this cell")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	if req.GetReclaim() {
		return s.reclaimStorageRecords(ctx, req, store, backend, tenant)
	}
	objects, next, err := store.ListObjectsPage(ctx, prefix, req.GetCursor())
	if err != nil {
		s.logger.WithError(err).Error("Storage records audit listing failed")
		return nil, status.Error(codes.Unavailable, "could not list media objects")
	}
	response := &foghornpb.AuditStorageAttemptsResponse{BackendId: backend, NextCursor: next, ScannedObjects: int32(len(objects))}
	assets := newStorageRecordAssets(namespace)
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, prefix) {
			return nil, status.Error(codes.Internal, "storage returned an object outside the audit prefix")
		}
		assets.add(object)
	}
	lookups, err := loadStorageRecordLookups(ctx, foghorndb.New(s.db), namespace, assets.keys())
	if err != nil {
		s.logger.WithError(err).Error("Storage records audit lookup failed")
		return nil, status.Error(codes.Internal, "could not read the records of stored objects")
	}
	response.Assets = assets.classify(lookups, tenant, time.Now(), artifacts.DeletedArtifactRetention)
	if namespace == "vod" && req.GetCursor() == "" {
		if err := s.auditStoredIndexes(ctx, response, tenant); err != nil {
			s.logger.WithError(err).Error("Storage records audit could not read stored index findings")
			return nil, status.Error(codes.Internal, "could not read stored index findings")
		}
	}
	if err := s.newStorageRecordReclaim(store, namespace).annotate(ctx, response.Assets); err != nil {
		s.logger.WithError(err).Error("Storage records audit reclaim check failed")
		return nil, status.Error(codes.Internal, "could not read the records of stored objects")
	}
	return response, nil
}

// storedIndexAuditLimit bounds the stored index findings one audit lists.
const storedIndexAuditLimit = 1000

// auditStoredIndexes adds the stored indexes that do not describe their
// media, and how many served ones are unverified or stored without a media
// identity, to the first vod/ page of a records audit. It reads the
// verifier's findings and compares media identities; it reads no index.
func (s *FoghornGRPCServer) auditStoredIndexes(ctx context.Context, response *foghornpb.AuditStorageAttemptsResponse, tenant string) error {
	q := foghorndb.New(s.db)
	rows, err := q.ListStoredIndexProblems(ctx, foghorndb.ListStoredIndexProblemsParams{TenantID: tenant, BatchLimit: storedIndexAuditLimit})
	if err != nil {
		return err
	}
	for _, row := range rows {
		response.IndexProblems = append(response.IndexProblems, auditedIndexProblem(row, time.Now()))
	}
	counts, err := q.CountUnverifiedStoredIndexes(ctx, tenant)
	if err != nil {
		return err
	}
	response.UnverifiedIndexes, response.UnboundIndexes = counts.Unverified, counts.Unbound
	return nil
}

// auditedIndexProblem reports one bad stored index with the state of its
// repair: repairing once the verifier retired or rebuilt it and may rebuild
// it again, unrepairable past its attempt limit, unrepaired while it is still
// served and no rebuild was queued yet.
func auditedIndexProblem(row foghorndb.ListStoredIndexProblemsRow, now time.Time) *foghornpb.AuditedMediaIndexProblem {
	item := &foghornpb.AuditedMediaIndexProblem{
		TenantId: row.TenantID, ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType, Kind: row.ProblemKind,
		Problem: row.Problem, IndexKey: row.IndexKey, IndexMediaKey: row.IndexMediaKey, MediaKey: row.MediaKey,
		IndexServed: row.IndexServed, RepairAttempts: row.DtshRepairAttempts,
	}
	switch {
	case row.DtshRepairAttempts >= jobs.StoredIndexMaxRepairs:
		item.RepairState = "unrepairable"
	case row.DtshRepairAttempts > 0 || !row.IndexServed:
		item.RepairState = "repairing"
	default:
		item.RepairState = "unrepaired"
	}
	if row.DtshRepairAfter.Valid && row.DtshRepairAfter.Time.After(now) {
		item.NextRepairAt = timestamppb.New(row.DtshRepairAfter.Time)
	}
	return item
}

// storageRecordObject names the asset an object key belongs to. vod/ attempts are skipped; a key whose path names no
// asset has an empty asset key.
func storageRecordObject(namespace, key string) (tenant, asset string, staging, skip bool) {
	parts := strings.Split(key, "/")
	switch namespace {
	case "dvr":
		// dvr/<tenant>/<stream>/<hash>/<file>
		if len(parts) < 5 || !storageRecordTenant(parts[1]) || !storageRecordHash(parts[3]) {
			return storageRecordKeyTenant(parts), "", false, false
		}
		return parts[1], parts[3], false, false
	case "vod":
		// vod/<tenant>/<hash>/<file>
		if len(parts) >= 4 && strings.Contains(parts[len(parts)-1], ".att-") {
			return "", "", false, true
		}
		if len(parts) < 4 || !storageRecordTenant(parts[1]) || !storageRecordHash(parts[2]) {
			return storageRecordKeyTenant(parts), "", false, false
		}
		return parts[1], parts[2], false, false
	default:
		// thumbnails/<asset>/<file>, thumbnails/<asset>/.staging/<attempt>/<file>, thumbnails/<asset>/v/<token>/<file>
		if len(parts) < 3 || !assetKeyComponent(parts[1]) {
			return "", "", false, false
		}
		return "", parts[1], len(parts) >= 4 && parts[2] == ".staging", false
	}
}

func storageRecordTenant(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value
}

func storageRecordHash(value string) bool { return len(value) <= 32 && assetKeyComponent(value) }

// storageRecordKeyTenant is the tenant component of a dvr/ or vod/ key that names no asset, when it is one.
func storageRecordKeyTenant(parts []string) string {
	if len(parts) > 1 && storageRecordTenant(parts[1]) {
		return parts[1]
	}
	return ""
}

type storageRecordAssetKey struct{ tenant, asset string }

type storageRecordAssets struct {
	namespace string
	order     []storageRecordAssetKey
	byKey     map[storageRecordAssetKey]*foghornpb.AuditedStorageAsset
}

func newStorageRecordAssets(namespace string) *storageRecordAssets {
	return &storageRecordAssets{namespace: namespace, byKey: make(map[storageRecordAssetKey]*foghornpb.AuditedStorageAsset)}
}

func (a *storageRecordAssets) add(object storage.ListedObject) {
	tenant, asset, staging, skip := storageRecordObject(a.namespace, object.Key)
	if skip {
		return
	}
	key := storageRecordAssetKey{tenant, asset}
	item, ok := a.byKey[key]
	if !ok {
		item = &foghornpb.AuditedStorageAsset{TenantId: tenant, AssetKey: asset, Namespace: a.namespace}
		a.byKey[key] = item
		a.order = append(a.order, key)
	}
	item.ObjectCount++
	item.SizeBytes += object.SizeBytes
	if staging {
		item.StagingObjectCount++
		item.StagingSizeBytes += object.SizeBytes
	}
	if !object.LastModified.IsZero() && (item.NewestModifiedAt == nil || object.LastModified.After(item.NewestModifiedAt.AsTime())) {
		item.NewestModifiedAt = timestamppb.New(object.LastModified)
	}
}

// keys returns the distinct asset keys the page names.
func (a *storageRecordAssets) keys() []string {
	seen := make(map[string]bool)
	var out []string
	for _, key := range a.order {
		if key.asset != "" && !seen[key.asset] {
			seen[key.asset] = true
			out = append(out, key.asset)
		}
	}
	return out
}

// storageRecordLookups holds the Foghorn rows of one page's assets, keyed by asset key.
type storageRecordLookups struct {
	artifacts   map[string]foghorndb.AuditStorageArtifactRecordsRow
	tombstones  map[string]bool
	pointers    map[string]string
	inFlight    map[string]string
	obligations map[string]foghorndb.AuditStorageStreamCleanupObligationsRow
}

func loadStorageRecordLookups(ctx context.Context, q *foghorndb.Queries, namespace string, keys []string) (storageRecordLookups, error) {
	lk := storageRecordLookups{
		artifacts: map[string]foghorndb.AuditStorageArtifactRecordsRow{}, tombstones: map[string]bool{},
		pointers: map[string]string{}, inFlight: map[string]string{},
		obligations: map[string]foghorndb.AuditStorageStreamCleanupObligationsRow{},
	}
	if len(keys) == 0 {
		return lk, nil
	}
	rows, err := q.AuditStorageArtifactRecords(ctx, keys)
	if err != nil {
		return lk, err
	}
	for _, row := range rows {
		lk.artifacts[row.ArtifactHash] = row
	}
	tombstones, err := q.AuditStorageCatalogTombstones(ctx, keys)
	if err != nil {
		return lk, err
	}
	for _, hash := range tombstones {
		lk.tombstones[hash] = true
	}
	if namespace != storageThumbnailsNamespace {
		return lk, nil
	}
	pointers, err := q.AuditStorageThumbnailPointers(ctx, keys)
	if err != nil {
		return lk, err
	}
	for _, row := range pointers {
		lk.pointers[row.AssetKey] = row.TenantID
	}
	inFlight, err := q.AuditStorageThumbnailInFlight(ctx, keys)
	if err != nil {
		return lk, err
	}
	for _, row := range inFlight {
		lk.inFlight[row.AssetKey] = row.TenantID
	}
	obligations, err := q.AuditStorageStreamCleanupObligations(ctx, keys)
	if err != nil {
		return lk, err
	}
	for _, row := range obligations {
		lk.obligations[row.AssetKey] = row
	}
	return lk, nil
}

// classify sets each asset's record and returns the assets in listing order. With a tenant filter, thumbnail assets
// whose record names another tenant, or none, are left out: thumbnail keys carry no tenant.
func (a *storageRecordAssets) classify(lk storageRecordLookups, tenantFilter string, now time.Time, retention time.Duration) []*foghornpb.AuditedStorageAsset {
	out := make([]*foghornpb.AuditedStorageAsset, 0, len(a.order))
	for _, key := range a.order {
		item := a.byKey[key]
		classifyStorageRecord(item, a.namespace, lk, now, retention)
		if tenantFilter != "" && item.GetTenantId() != tenantFilter {
			continue
		}
		out = append(out, item)
	}
	return out
}

// classifyStorageRecord sets the record of one asset. An artifact row of the key's tenant decides first: deleted,
// then an active retain hold, then an unfinished upload or recording, else live. Without one, a stream's thumbnail
// cleanup obligation (pending: awaiting its sweep; cleaned: tombstone), the active thumbnail pointer, an unfinished
// thumbnail attempt and a catalog tombstone follow in that order.
func classifyStorageRecord(item *foghornpb.AuditedStorageAsset, namespace string, lk storageRecordLookups, now time.Time, retention time.Duration) {
	if item.GetAssetKey() == "" {
		item.Record = storageRecordUnattributed
		return
	}
	asset := item.GetAssetKey()
	if row, ok := lk.artifacts[asset]; ok && (namespace == storageThumbnailsNamespace || row.TenantID == item.GetTenantId()) {
		item.TenantId = row.TenantID
		item.Status = row.Status
		switch {
		case row.Status == "deleted":
			item.Record = storageRecordDeleted
			if row.HasUpdatedAt {
				item.PurgeEligibleAt = timestamppb.New(row.UpdatedAt.Add(retention))
			}
		case row.OperatorRetainUntil.Valid && row.OperatorRetainUntil.Time.After(now):
			item.Record = storageRecordRetained
			item.RetainUntil = timestamppb.New(row.OperatorRetainUntil.Time)
		case storageRecordInProgressStatuses[row.Status] || row.SyncStatus == "in_progress":
			item.Record = storageRecordInProgress
		default:
			item.Record = storageRecordLive
		}
		return
	}
	if namespace == storageThumbnailsNamespace {
		if o, ok := lk.obligations[asset]; ok {
			item.TenantId = o.TenantID
			item.Status = o.Status
			if o.Status == "pending" {
				item.Record = storageRecordDeleted
				item.PurgeEligibleAt = timestamppb.New(o.NextAttemptAt)
			} else {
				item.Record = storageRecordTombstone
			}
			return
		}
		if t, ok := lk.pointers[asset]; ok {
			item.TenantId = t
			item.Record = storageRecordLive
			return
		}
		if t, ok := lk.inFlight[asset]; ok {
			item.TenantId = t
			item.Record = storageRecordInProgress
			return
		}
	}
	if lk.tombstones[asset] {
		item.Record = storageRecordTombstone
		return
	}
	item.Record = storageRecordNone
}
