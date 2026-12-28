package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// storageRecordReclaimMaxKeys bounds the keys of one records reclaim request and the objects of one asset a
	// records reclaim removes.
	storageRecordReclaimMaxKeys = 1000
	storageRecordReclaimRPC     = 10 * time.Second
	storageClusterListPageSize  = 200
	storageClusterListMaxPages  = 100
	// storageArtifactHashLength is the width of an artifact hash, and of the hashes Commodore keeps deletions of.
	storageArtifactHashLength = 32
)

// catalogIdentifierResolver answers whether Commodore knows an identifier as a stream, a stream's or asset's ID, or
// a clip, recording or VOD (chapters included) hash, and which catalog deletions it recorded for a hash.
type catalogIdentifierResolver interface {
	ResolveIdentifier(ctx context.Context, identifier string) (*commodorepb.ResolveIdentifierResponse, error)
	ResolveDeletedArtifact(ctx context.Context, artifactHash string) (*commodorepb.ResolveDeletedArtifactResponse, error)
}

// storageCatalogResolver is nil when this cell has no Commodore connection.
var storageCatalogResolver = func() catalogIdentifierResolver {
	if control.CommodoreClient == nil {
		return nil
	}
	return control.CommodoreClient
}

// storageClusterLister lists one page of Quartermaster's clusters.
type storageClusterLister func(ctx context.Context, after string) (clusters []*quartermasterpb.InfrastructureCluster, next string, err error)

// SetStorageKeyspaceClusters gives the records reclaim Quartermaster's cluster list and this cell's id, from which
// it learns whether another cell writes under this cell's bucket.
func (s *FoghornGRPCServer) SetStorageKeyspaceClusters(list storageClusterLister, cellID string) {
	s.storageClusters = list
	s.storageCellID = strings.TrimSpace(cellID)
}

// storageRecordReclaim decides, for the vod and thumbnails assets without a record, which objects a records reclaim
// may remove. Every read that fails or cannot answer keeps the objects.
type storageRecordReclaim struct {
	s         *FoghornGRPCServer
	store     storageAuditStore
	namespace string
	now       time.Time
	// keyspaceRefusal is why no object of this cell's store may go: another cell writes under the same bucket and
	// prefix, or that cannot be read. Empty when the store is this cell's alone. Read once, at the first asset.
	keyspaceRefusal string
	keyspaceRead    bool
	// ownClusters are the clusters of this cell and the clusters it controls: their artifacts' rows are in this
	// cell's database. Read with the keyspace.
	ownClusters map[string]bool
	catalog     catalogIdentifierResolver
}

func (s *FoghornGRPCServer) newStorageRecordReclaim(store storageAuditStore, namespace string) *storageRecordReclaim {
	return &storageRecordReclaim{s: s, store: store, namespace: namespace, now: time.Now(), catalog: storageCatalogResolver()}
}

// storageKeyspaceRefusal is empty when no cluster of another cell names this cell's bucket under a prefix that
// nests with this cell's prefix. Every S3-enabled cell's descriptor is on its Quartermaster cluster row (Foghorn
// refuses to adopt one from its own environment), so the cluster list covers every cell's keyspace. The comparison
// leaves endpoint and region out, so a bucket name that another provider also uses refuses rather than passes.
// It also returns the clusters whose artifact rows are in this cell's database: those of this cell and those it
// controls.
func (s *FoghornGRPCServer) storageKeyspaceRefusal(ctx context.Context) (string, map[string]bool) {
	descriptor, ok := s.s3Client.(interface {
		BackendDescriptor() (bucket, endpoint, region, prefix string)
	})
	if !ok {
		return "this cell's storage descriptor is unknown", nil
	}
	bucket, _, _, prefix := descriptor.BackendDescriptor()
	if s.storageClusters == nil || s.storageCellID == "" {
		return "the cluster list is not available to prove no other cell shares this bucket", nil
	}
	own := map[string]bool{}
	after := ""
	for range storageClusterListMaxPages {
		listCtx, cancel := context.WithTimeout(ctx, storageRecordReclaimRPC)
		clusters, next, err := s.storageClusters(listCtx, after)
		cancel()
		if err != nil {
			return "the cluster list could not be read: " + status.Convert(err).Message(), nil
		}
		for _, cluster := range clusters {
			cell := strings.TrimSpace(cluster.GetCellId())
			if cell == "" {
				cell = cluster.GetClusterId()
			}
			// A cluster this cell controls stores through this Foghorn, whose database holds its records.
			if cell == s.storageCellID || strings.TrimSpace(cluster.GetControlCellId()) == s.storageCellID {
				own[cluster.GetClusterId()] = true
				continue
			}
			if cluster.GetS3Bucket() != bucket {
				continue
			}
			if !cluster.GetS3PrefixPresent() || strings.HasPrefix(prefix, cluster.GetS3Prefix()) || strings.HasPrefix(cluster.GetS3Prefix(), prefix) {
				return fmt.Sprintf("cluster %s of cell %s also stores in bucket %s", cluster.GetClusterId(), cell, bucket), nil
			}
		}
		if next == "" {
			return "", own
		}
		if next == after {
			return "the cluster list did not advance", nil
		}
		after = next
	}
	return "the cluster list has more pages than the reclaim reads", nil
}

// storageRecordAssetPrefix is the directory a records reclaim removes for an asset, empty when the namespace is
// never reclaimed.
func storageRecordAssetPrefix(namespace, tenant, asset string) string {
	switch {
	case asset == "":
		return ""
	case namespace == "vod" && tenant != "":
		return "vod/" + tenant + "/" + asset + "/"
	case namespace == storageThumbnailsNamespace:
		return artifacts.BuildThumbnailPrefix(asset)
	}
	return ""
}

// evaluate returns every object under the asset's directory when they may all be removed, or why they stay. The
// Foghorn holds are read without a lock here; apply reads them again under the asset lock.
func (r *storageRecordReclaim) evaluate(ctx context.Context, tenant, asset string) ([]storage.ListedObject, string, error) {
	prefix := storageRecordAssetPrefix(r.namespace, tenant, asset)
	if prefix == "" {
		return nil, "recordings and objects that name no asset are never reclaimed", nil
	}
	if !r.keyspaceRead {
		r.keyspaceRefusal, r.ownClusters = r.s.storageKeyspaceRefusal(ctx)
		r.keyspaceRead = true
	}
	if r.keyspaceRefusal != "" {
		return nil, r.keyspaceRefusal, nil
	}
	objects, reason := r.listAsset(ctx, prefix)
	if reason != "" {
		return nil, reason, nil
	}
	if reason := r.catalogReason(ctx, asset); reason != "" {
		return nil, reason, nil
	}
	holds, err := foghorndb.New(r.s.db).StorageNoRecordReclaimHolds(ctx, asset)
	if err != nil {
		return nil, "", err
	}
	if reason := storageReclaimHoldReason(holds); reason != "" {
		return nil, reason, nil
	}
	return objects, "", nil
}

// listAsset lists the whole directory. A failed or unbounded listing, or any object written within the reclaim's
// minimum age or without a modification time, keeps the directory.
func (r *storageRecordReclaim) listAsset(ctx context.Context, prefix string) ([]storage.ListedObject, string) {
	var objects []storage.ListedObject
	seen := map[string]bool{}
	cutoff := r.now.Add(-storageReclaimMinAge)
	for cursor := ""; ; {
		page, next, err := r.store.ListObjectsPage(ctx, prefix, cursor)
		if err != nil {
			r.s.logger.WithError(err).WithField("prefix", prefix).Warn("Records reclaim could not list an asset directory")
			return nil, "the asset's directory could not be listed"
		}
		for _, object := range page {
			if !strings.HasPrefix(object.Key, prefix) {
				return nil, "storage listed an object outside the asset's directory"
			}
			if object.LastModified.IsZero() {
				return nil, "an object has no modification time"
			}
			if !object.LastModified.Before(cutoff) {
				return nil, "an object was written within the last 24 hours"
			}
			objects = append(objects, object)
		}
		if len(objects) > storageRecordReclaimMaxKeys {
			return nil, "the asset holds more objects than one reclaim removes"
		}
		if next == "" {
			break
		}
		if seen[next] {
			return nil, "the asset's listing did not advance"
		}
		seen[next] = true
		cursor = next
	}
	if len(objects) == 0 {
		return nil, "the asset's directory is empty"
	}
	return objects, ""
}

// catalogReason asks Commodore, the owner of streams, stream thumbnails and every asset's catalog entry across
// cells, whether the asset key names anything. Only a successful "not found" lets the objects go. The call carries
// only this service's identity: an operator's tenant on the context would narrow the lookup to that tenant.
func (r *storageRecordReclaim) catalogReason(ctx context.Context, asset string) string {
	if r.catalog == nil {
		return "Commodore is not connected to prove no stream or asset owns the key"
	}
	lookupCtx, cancel := context.WithTimeout(context.Background(), storageRecordReclaimRPC)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	resp, err := r.catalog.ResolveIdentifier(lookupCtx, asset)
	if err != nil {
		return "Commodore could not be asked whether a stream or asset owns the key: " + status.Convert(err).Message()
	}
	if resp.GetFound() {
		return "Commodore knows the key as a " + resp.GetIdentifierType()
	}
	// A deleted artifact stays restorable while its origin cell keeps the deleted row, and only that cell's
	// database shows it. A deletion by this cell is decided by this cell's rows, which the holds read; a deletion by
	// any other cell keeps the objects, since this cell may hold no record of it at all. A key longer than an artifact
	// hash, such as a stream's UUID, names no artifact and was decided by the identifier lookup.
	if len(asset) > storageArtifactHashLength {
		return ""
	}
	deleted, err := r.catalog.ResolveDeletedArtifact(lookupCtx, asset)
	if err != nil {
		return "Commodore could not be asked whether an artifact of the key was deleted: " + status.Convert(err).Message()
	}
	for _, deletion := range deleted.GetDeleted() {
		if !r.ownClusters[deletion.GetOriginClusterId()] {
			return fmt.Sprintf("Commodore records the deletion of a %s by cluster %s, whose cell may still restore it", deletion.GetKind(), deletion.GetOriginClusterId())
		}
	}
	return ""
}

func storageReclaimHoldReason(h foghorndb.StorageNoRecordReclaimHoldsRow) string {
	switch {
	case h.ArtifactRow:
		return "a Foghorn artifact row exists"
	case h.CatalogAuthority:
		return "this cell holds a catalog authority for the asset"
	case h.CreationCommand:
		return "a creation command for the asset is pending"
	case h.PublicationLedger:
		return "a publication of the asset is recorded"
	case h.ThumbnailRecord:
		return "a thumbnail pointer, attempt or cleanup obligation names the asset"
	case h.RestoreAttempt:
		return "an operator restore of the asset is recorded"
	case h.RecordingChapter:
		return "a chapter of a recording has the asset's hash"
	}
	return ""
}

func storageReclaimObjects(objects []storage.ListedObject, role string) []*foghornpb.InspectedStorageObject {
	out := make([]*foghornpb.InspectedStorageObject, 0, len(objects))
	for _, object := range objects {
		out = append(out, &foghornpb.InspectedStorageObject{Key: object.Key, Role: role, SizeBytes: object.SizeBytes, ModifiedAt: timestamppb.New(object.LastModified)})
	}
	return out
}

// annotate adds, to each vod or thumbnails asset of a dry-run page without a record, the objects a reclaim would
// remove or why it keeps them.
func (r *storageRecordReclaim) annotate(ctx context.Context, assets []*foghornpb.AuditedStorageAsset) error {
	if r.namespace == "dvr" {
		return nil
	}
	for _, asset := range assets {
		if asset.GetRecord() != storageRecordNone {
			continue
		}
		objects, reason, err := r.evaluate(ctx, asset.GetTenantId(), asset.GetAssetKey())
		if err != nil {
			return err
		}
		asset.KeepReason = reason
		asset.ReclaimObjects = storageReclaimObjects(objects, "reclaimable")
	}
	return nil
}

// reclaimStorageRecords enqueues the named keys for deletion, asset by asset. An asset goes only when its directory
// still holds exactly the named keys, every check of the dry run still passes, and, under the asset lock that
// thumbnail publication, purge, authority projection and VOD creation also take, no Foghorn record of it exists.
func (s *FoghornGRPCServer) reclaimStorageRecords(ctx context.Context, req *foghornpb.AuditStorageAttemptsRequest, store storageAuditStore, backend, tenant string) (*foghornpb.AuditStorageAttemptsResponse, error) {
	namespace := req.GetNamespace()
	if namespace == "dvr" {
		return nil, status.Error(codes.InvalidArgument, "recordings are never reclaimed by the records audit")
	}
	if namespace == storageThumbnailsNamespace && tenant != "" {
		return nil, status.Error(codes.InvalidArgument, "thumbnail keys carry no tenant; reclaim them without a tenant filter")
	}
	keys := req.GetReclaimKeys()
	if len(keys) > storageRecordReclaimMaxKeys {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d reclaim keys per request", storageRecordReclaimMaxKeys)
	}
	type named struct {
		tenant, asset string
		keys          []string
	}
	var order []storageRecordAssetKey
	groups := map[storageRecordAssetKey]*named{}
	for _, key := range keys {
		keyTenant, asset := storageReclaimKeyAsset(namespace, key)
		if asset == "" || (tenant != "" && keyTenant != tenant) {
			return nil, status.Errorf(codes.InvalidArgument, "reclaim key %q names no reclaimable asset of %s/", key, namespace)
		}
		id := storageRecordAssetKey{keyTenant, asset}
		group, ok := groups[id]
		if !ok {
			group = &named{tenant: keyTenant, asset: asset}
			groups[id] = group
			order = append(order, id)
		}
		if slices.Contains(group.keys, key) {
			return nil, status.Errorf(codes.InvalidArgument, "reclaim key %q is named twice", key)
		}
		group.keys = append(group.keys, key)
	}
	response := &foghornpb.AuditStorageAttemptsResponse{BackendId: backend}
	r := s.newStorageRecordReclaim(store, namespace)
	for _, id := range order {
		group := groups[id]
		item := &foghornpb.AuditedStorageAsset{TenantId: group.tenant, AssetKey: group.asset, Namespace: namespace, Record: storageRecordNone}
		response.Assets = append(response.Assets, item)
		objects, reason, err := r.evaluate(ctx, group.tenant, group.asset)
		if err != nil {
			s.logger.WithError(err).Error("Records reclaim could not read an asset's records")
			return nil, status.Error(codes.Internal, "could not read the records of stored objects")
		}
		if reason == "" && !sameStorageKeys(objects, group.keys) {
			reason = "the asset's objects changed since the dry run"
		}
		for _, object := range objects {
			item.ObjectCount++
			item.SizeBytes += object.SizeBytes
		}
		if reason != "" {
			item.KeepReason = reason
			continue
		}
		reason, err = s.enqueueStorageRecordReclaim(ctx, backend, group.asset, objects)
		if err != nil {
			s.logger.WithError(err).Error("Records reclaim could not enqueue an asset's objects")
			return nil, status.Error(codes.Internal, "could not enqueue the objects for deletion")
		}
		if reason != "" {
			item.KeepReason = reason
			continue
		}
		item.ReclaimObjects = storageReclaimObjects(objects, "enqueued")
		for _, object := range objects {
			s.logger.WithFields(logging.Fields{"actor_user_id": ctxkeys.GetUserID(ctx), "tenant_id": group.tenant, "asset_key": group.asset,
				"backend_id": backend, "object_key": object.Key, "size_bytes": object.SizeBytes}).Info("Operator enqueued an object without any record for cleanup")
		}
	}
	return response, nil
}

// storageReclaimKeyAsset names the asset whose directory holds a key: vod/<tenant>/<hash>/<file...> or
// thumbnails/<asset>/<file...>. Attempt objects count: a records reclaim removes the whole directory.
func storageReclaimKeyAsset(namespace, key string) (tenant, asset string) {
	parts := strings.Split(key, "/")
	switch {
	case namespace == "vod" && len(parts) >= 4 && parts[0] == "vod" && storageRecordTenant(parts[1]) && storageRecordHash(parts[2]) && parts[len(parts)-1] != "":
		return parts[1], parts[2]
	case namespace == storageThumbnailsNamespace && len(parts) >= 3 && parts[0] == storageThumbnailsNamespace && assetKeyComponent(parts[1]) && parts[len(parts)-1] != "":
		return "", parts[1]
	}
	return "", ""
}

func sameStorageKeys(objects []storage.ListedObject, keys []string) bool {
	if len(objects) != len(keys) {
		return false
	}
	listed := make([]string, 0, len(objects))
	for _, object := range objects {
		listed = append(listed, object.Key)
	}
	named := slices.Clone(keys)
	slices.Sort(listed)
	slices.Sort(named)
	return slices.Equal(listed, named)
}

// enqueueStorageRecordReclaim reads the Foghorn holds again under the asset lock and enqueues the objects in the
// same transaction, so a VOD creation of the same id either commits first and keeps them, or sees the queued
// deletes and waits for them.
func (s *FoghornGRPCServer) enqueueStorageRecordReclaim(ctx context.Context, backend, asset string, objects []storage.ListedObject) (string, error) {
	var reason string
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		reason = ""
		q := foghorndb.New(tx)
		if err := q.LockThumbnailAsset(ctx, foghorndb.LockThumbnailAssetParams{LockNamespace: artifacts.ThumbnailAssetLockNamespace, AssetKey: asset}); err != nil {
			return err
		}
		holds, err := q.StorageNoRecordReclaimHolds(ctx, asset)
		if err != nil {
			return err
		}
		if reason = storageReclaimHoldReason(holds); reason != "" {
			return nil
		}
		for _, object := range objects {
			if _, err := q.EnqueueOperatorStorageReclaim(ctx, foghorndb.EnqueueOperatorStorageReclaimParams{ObjectKey: object.Key, BackendID: backend}); err != nil {
				return err
			}
		}
		return nil
	})
	return reason, err
}

// errStorageReclaimPending refuses to create an artifact while deletes of an earlier object under its directory are
// queued: the queue would remove what the new artifact writes there.
var errStorageReclaimPending = status.Error(codes.Unavailable, "objects under this artifact's directory are being deleted; retry shortly")

// fenceStorageRecordReclaim takes the asset lock of a VOD about to be created and refuses while a delete under its
// directory is queued. Callers run it in the transaction that inserts the artifact row.
func fenceStorageRecordReclaim(ctx context.Context, q *foghorndb.Queries, tenant, hash string) error {
	if err := q.LockThumbnailAsset(ctx, foghorndb.LockThumbnailAssetParams{LockNamespace: artifacts.ThumbnailAssetLockNamespace, AssetKey: hash}); err != nil {
		return err
	}
	pending, err := q.StorageReclaimPendingUnder(ctx, "vod/"+tenant+"/"+hash+"/")
	if err != nil {
		return err
	}
	if pending {
		return errStorageReclaimPending
	}
	return nil
}
