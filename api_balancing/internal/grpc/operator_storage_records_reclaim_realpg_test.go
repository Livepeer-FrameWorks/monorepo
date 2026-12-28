//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvr"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// reclaimStore lists by prefix, one object per page so every directory listing pages, and fails listings under
// failPrefix.
type reclaimStore struct {
	S3ClientInterface
	objects    []storage.ListedObject
	failPrefix string
}

func (s *reclaimStore) ListObjectsPage(_ context.Context, prefix, cursor string) ([]storage.ListedObject, string, error) {
	if s.failPrefix != "" && strings.HasPrefix(prefix, s.failPrefix) {
		return nil, "", errors.New("listing interrupted")
	}
	var matched []storage.ListedObject
	for _, o := range s.objects {
		if strings.HasPrefix(o.Key, prefix) {
			matched = append(matched, o)
		}
	}
	slices.SortFunc(matched, func(a, b storage.ListedObject) int { return strings.Compare(a.Key, b.Key) })
	start := 0
	if cursor != "" {
		start = slices.IndexFunc(matched, func(o storage.ListedObject) bool { return o.Key == cursor })
		if start < 0 {
			return nil, "", errors.New("unknown cursor")
		}
	}
	if start >= len(matched) {
		return nil, "", nil
	}
	if start+1 < len(matched) {
		return matched[start : start+1], matched[start+1].Key, nil
	}
	return matched[start:], "", nil
}
func (s *reclaimStore) ListExportObjectsPage(ctx context.Context, prefix, cursor string) ([]storage.ListedObject, string, error) {
	return s.ListObjectsPage(ctx, prefix, cursor)
}
func (*reclaimStore) ParseLocalS3URL(url string) (string, error) { return url, nil }
func (*reclaimStore) BackendDescriptor() (string, string, string, string) {
	return "media-bucket", "https://store.invalid", "eu", "eu-cell"
}

// reclaimCatalog answers like Commodore's identifier lookup and its catalog deletion markers.
type reclaimCatalog struct {
	known map[string]string
	fail  map[string]bool
	// deletedBy is the origin cluster of a hash's catalog deletion.
	deletedBy  map[string]string
	deleteFail map[string]bool
}

func (c *reclaimCatalog) ResolveDeletedArtifact(_ context.Context, hash string) (*commodorepb.ResolveDeletedArtifactResponse, error) {
	// A Commodore that predates the long-key answer refuses a stream's UUID.
	if len(hash) > 32 {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash is required, at most 32 characters")
	}
	if c.deleteFail[hash] {
		return nil, status.Error(codes.Unavailable, "commodore down")
	}
	resp := &commodorepb.ResolveDeletedArtifactResponse{}
	if origin, ok := c.deletedBy[hash]; ok {
		resp.Deleted = append(resp.Deleted, &commodorepb.DeletedArtifact{Kind: "vod", OriginClusterId: origin})
	}
	return resp, nil
}

func (c *reclaimCatalog) ResolveIdentifier(_ context.Context, id string) (*commodorepb.ResolveIdentifierResponse, error) {
	if c.fail[id] {
		return nil, status.Error(codes.Unavailable, "commodore down")
	}
	if kind, ok := c.known[id]; ok {
		return &commodorepb.ResolveIdentifierResponse{Found: true, IdentifierType: kind}, nil
	}
	return &commodorepb.ResolveIdentifierResponse{}, nil
}

type reclaimFixture struct {
	t       *testing.T
	db      *sql.DB
	s       *FoghornGRPCServer
	store   *reclaimStore
	catalog *reclaimCatalog
	tenant  string
	backend string
	old     time.Time
	// clusters is Quartermaster's cluster list; clusterErr fails it.
	clusters   []*quartermasterpb.InfrastructureCluster
	clusterErr error
	// records is the record the last dry run gave each asset key.
	records map[string]string
}

func newReclaimFixture(t *testing.T) *reclaimFixture {
	f := &reclaimFixture{t: t, db: startFoghornGRPCRealPG(t), store: &reclaimStore{}, catalog: &reclaimCatalog{known: map[string]string{}, fail: map[string]bool{}, deletedBy: map[string]string{}, deleteFail: map[string]bool{}},
		tenant: uuid.NewString(), old: time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)}
	f.s = &FoghornGRPCServer{db: f.db, logger: logging.NewLogger(), s3Client: f.store}
	f.backend = f.s.localBackendID()
	f.clusters = []*quartermasterpb.InfrastructureCluster{
		{ClusterId: "eu-media", CellId: "eu", S3Bucket: "media-bucket", S3Prefix: "eu-cell", S3PrefixPresent: true},
		{ClusterId: "us-media", CellId: "us", S3Bucket: "us-bucket", S3Prefix: "", S3PrefixPresent: true},
		{ClusterId: "eu-edge", CellId: "eu"},
		// A cluster in its own cell that this cell controls stores through this Foghorn.
		{ClusterId: "eu-private", CellId: "eu-private", ControlCellId: "eu", S3Bucket: "media-bucket", S3Prefix: "eu-cell", S3PrefixPresent: true},
	}
	f.s.SetStorageKeyspaceClusters(func(_ context.Context, after string) ([]*quartermasterpb.InfrastructureCluster, string, error) {
		if f.clusterErr != nil {
			return nil, "", f.clusterErr
		}
		// Two pages, so the reclaim reads past the first.
		if after == "" {
			return f.clusters[:1], "page-2", nil
		}
		return f.clusters[1:], "", nil
	}, "eu")
	previous := storageCatalogResolver
	storageCatalogResolver = func() catalogIdentifierResolver { return f.catalog }
	t.Cleanup(func() { storageCatalogResolver = previous })
	return f
}

func (f *reclaimFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

func (f *reclaimFixture) put(key string, modified time.Time) {
	f.store.objects = append(f.store.objects, storage.ListedObject{Key: key, SizeBytes: 100, LastModified: modified})
}

// orphan seeds a .dtsh-only VOD directory and its thumbnails without any record.
func (f *reclaimFixture) orphan(hash string) (vodKey string, thumbs []string) {
	vodKey = "vod/" + f.tenant + "/" + hash + "/" + hash + ".mov.dtsh"
	f.put(vodKey, f.old)
	for _, name := range []string{"poster.jpg", "sprite.jpg", "sprite.vtt"} {
		key := "thumbnails/" + hash + "/v/tok/" + name
		f.put(key, f.old)
		thumbs = append(thumbs, key)
	}
	return vodKey, thumbs
}

// dryRun returns each no_record asset of the namespace: its reclaim keys, or its keep reason.
func (f *reclaimFixture) dryRun(namespace, tenant string) (map[string][]string, map[string]string) {
	f.t.Helper()
	keys, kept := map[string][]string{}, map[string]string{}
	f.records = map[string]string{}
	for cursor := ""; ; {
		page, err := f.s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), &foghornpb.AuditStorageAttemptsRequest{
			Namespace: namespace, TenantId: tenant, Records: true, Cursor: cursor,
		})
		if err != nil {
			f.t.Fatalf("dry run of %s: %v", namespace, err)
		}
		for _, a := range page.GetAssets() {
			f.records[a.GetAssetKey()] = a.GetRecord()
			if a.GetRecord() != storageRecordNone {
				if a.GetKeepReason() != "" || len(a.GetReclaimObjects()) > 0 {
					f.t.Fatalf("asset %s with record %s carries a reclaim verdict", a.GetAssetKey(), a.GetRecord())
				}
				continue
			}
			if a.GetKeepReason() != "" {
				kept[a.GetAssetKey()] = a.GetKeepReason()
				continue
			}
			for _, o := range a.GetReclaimObjects() {
				if o.GetRole() != "reclaimable" {
					f.t.Fatalf("dry run object %s role %q", o.GetKey(), o.GetRole())
				}
				if !slices.Contains(keys[a.GetAssetKey()], o.GetKey()) {
					keys[a.GetAssetKey()] = append(keys[a.GetAssetKey()], o.GetKey())
				}
			}
		}
		if cursor = page.GetNextCursor(); cursor == "" {
			return keys, kept
		}
	}
}

func (f *reclaimFixture) reclaim(namespace string, keys ...string) (*foghornpb.AuditStorageAttemptsResponse, error) {
	return f.s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), &foghornpb.AuditStorageAttemptsRequest{
		Namespace: namespace, Records: true, Reclaim: true, ReclaimKeys: keys,
	})
}

func (f *reclaimFixture) queued() []string {
	f.t.Helper()
	rows, err := f.db.QueryContext(f.t.Context(), `SELECT object_key FROM foghorn.staging_cleanup_queue WHERE backend_id = $1 ORDER BY object_key`, f.backend)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, key)
	}
	return out
}

// The dry run lists exactly the old directories no record, Commodore entry or other cell owns, and the reclaim
// enqueues exactly those keys on the durable delete queue.
func TestRecordsReclaimRemovesOnlyOldObjectsWithoutAnyRecord_RealPG(t *testing.T) {
	f := newReclaimFixture(t)
	vodKey, thumbs := f.orphan("orphan1")
	// A live asset, an object written now and an asset Commodore still knows keep their objects.
	f.exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,backend_id) VALUES ('live1','vod',$1,'ready',$2)`, f.tenant, f.backend)
	f.put("vod/"+f.tenant+"/live1/live1.mkv", f.old)
	f.put("thumbnails/live1/v/tok/poster.jpg", f.old)
	f.put("vod/"+f.tenant+"/fresh1/fresh1.mov.dtsh", time.Now())
	f.orphan("known1")
	f.catalog.known["known1"] = "vod"
	streamThumb := uuid.NewString()
	f.put("thumbnails/"+streamThumb+"/v/tok/poster.jpg", f.old)
	f.catalog.known[streamThumb] = "stream_id"
	// Another cell deleted remote1: its row, and a restore of it, are in that cell. This cell deleted purged1 and
	// holds no row of it any more: its own purge removed the row after the bytes.
	f.orphan("remote1")
	f.catalog.deletedBy["remote1"] = "us-media"
	purgedKey, _ := f.orphan("purged1")
	f.catalog.deletedBy["purged1"] = "eu-private"

	vods, keptVods := f.dryRun("vod", f.tenant)
	if len(vods) != 2 || !slices.Equal(vods["orphan1"], []string{vodKey}) || !slices.Equal(vods["purged1"], []string{purgedKey}) {
		t.Fatalf("vod dry run lists %v, want only the orphan's and this cell's purged asset's index", vods)
	}
	if keptVods["fresh1"] != "an object was written within the last 24 hours" || !strings.Contains(keptVods["known1"], "Commodore knows the key as a vod") ||
		keptVods["remote1"] != "Commodore records the deletion of a vod by cluster us-media, whose cell may still restore it" {
		t.Fatalf("vod keep reasons %v", keptVods)
	}
	f.catalog.deletedBy["purged1"] = "us-media"
	// Thumbnails of a stream sit under its UUID: those of a stream Commodore no longer knows, without any record
	// here, go; a stream's cleanup obligation keeps its own.
	goneStream, sweptStream := uuid.NewString(), uuid.NewString()
	var goneThumbs []string
	for _, name := range []string{"poster.jpg", "sprite.jpg"} {
		key := "thumbnails/" + goneStream + "/v/tok/" + name
		f.put(key, f.old)
		goneThumbs = append(goneThumbs, key)
		f.put("thumbnails/"+sweptStream+"/v/tok/"+name, f.old)
	}
	f.exec(`INSERT INTO foghorn.stream_cleanup_obligation(asset_key,tenant_id,status) VALUES ($1,$2,'pending')`, sweptStream, f.tenant)
	thumbKeys, keptThumbs := f.dryRun("thumbnails", "")
	if len(thumbKeys) != 2 || !slices.Equal(thumbKeys["orphan1"], thumbs) || !slices.Equal(thumbKeys[goneStream], goneThumbs) {
		t.Fatalf("thumbnail dry run lists %v, want only the orphan's thumbnails %v and the gone stream's %v", thumbKeys, thumbs, goneThumbs)
	}
	if _, listed := thumbKeys[sweptStream]; listed {
		t.Fatalf("thumbnails under a stream's cleanup obligation were listed: %v", thumbKeys)
	}
	if !strings.Contains(keptThumbs[streamThumb], "stream_id") || !strings.Contains(keptThumbs["known1"], "vod") {
		t.Fatalf("thumbnail keep reasons %v", keptThumbs)
	}
	if queued := f.queued(); len(queued) != 0 {
		t.Fatalf("the dry run enqueued %v", queued)
	}

	if _, err := f.reclaim("vod", vodKey); err != nil {
		t.Fatal(err)
	}
	page, err := f.reclaim("thumbnails", thumbs...)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.GetAssets()) != 1 || len(page.GetAssets()[0].GetReclaimObjects()) != 3 || page.GetAssets()[0].GetReclaimObjects()[0].GetRole() != "enqueued" {
		t.Fatalf("thumbnail reclaim answered %v", page.GetAssets())
	}
	if _, err := f.reclaim("thumbnails", goneThumbs...); err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{vodKey}, thumbs...), goneThumbs...)
	slices.Sort(want)
	if got := f.queued(); !slices.Equal(got, want) {
		t.Fatalf("queued %v, want %v", got, want)
	}

	// A VOD created under the reclaimed id waits until the queued deletes ran.
	if err := fenceStorageRecordReclaim(t.Context(), foghorndb.New(f.db), f.tenant, "orphan1"); !errors.Is(err, errStorageReclaimPending) {
		t.Fatalf("creating a VOD over queued deletes: %v, want the pending refusal", err)
	}
	if err := fenceStorageRecordReclaim(t.Context(), foghorndb.New(f.db), f.tenant, "other1"); err != nil {
		t.Fatalf("creating an unrelated VOD: %v", err)
	}
}

// Every Foghorn record keeps an asset: a row of any status or tenant (a recording or chapter that retention deleted
// against the customer's choice stays restorable), a catalog authority, a pending creation command, a publication,
// and a thumbnail pointer, attempt or cleanup obligation.
func TestRecordsReclaimKeepsAssetsWithAnyFoghornRecord_RealPG(t *testing.T) {
	f := newReclaimFixture(t)
	other := uuid.NewString()
	f.exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,deletion_cause,backend_id,updated_at) VALUES
		('expired1','dvr',$1,'deleted','retention',$2,NOW() - INTERVAL '40 days'),
		('chapter1','vod',$1,'deleted','retention',$2,NOW() - INTERVAL '40 days'),
		('foreign1','vod',$3,'ready',NULL,$2,NOW())`, f.tenant, f.backend, other)
	f.exec(`INSERT INTO foghorn.media_object_authority_projection(authority_id,authority_version,object_kind,tenant_id,internal_name,
		playback_id,lifecycle,playback_policy_kind,playback_policy,artifact_id,artifact_hash,artifact_kind,valid_until)
		VALUES ('auth-1',1,'artifact',$1,'n','p','active','public','\x00','art-1','authority1','vod',NOW() + INTERVAL '1 day')`, f.tenant)
	f.exec(`INSERT INTO foghorn.artifact_creation_commands(request_id,tenant_id,kind,artifact_hash,status) VALUES ($1,$2,'vod','command1','accepted')`, uuid.NewString(), f.tenant)
	f.exec(`INSERT INTO foghorn.freeze_publication_ledger(object_key,artifact_hash,tenant_id,request_id,guarded,backend_id)
		VALUES ('vod/x/ledger1/ledger1.mkv','ledger1',$1,'r',true,$2)`, f.tenant, f.backend)
	f.exec(`INSERT INTO foghorn.thumbnail_task_assignment(attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,claim_seq,expiry)
		VALUES ('att-1',$1,'attempt1','node','cluster','uploading',4503599627370500,NOW() + INTERVAL '1 hour')`, f.tenant)
	f.exec(`INSERT INTO foghorn.stream_cleanup_obligation(asset_key,tenant_id,status) VALUES ('obligation1',$1,'cleaned')`, f.tenant)
	// Only the catalog's signed deletion is left of tombstone1 here, as on a cell that stored an artifact whose row
	// lives in another cell.
	f.exec(`INSERT INTO foghorn.media_object_authority_projection(authority_id,authority_version,object_kind,tenant_id,internal_name,
		playback_id,lifecycle,playback_policy_kind,playback_policy,artifact_id,artifact_hash,artifact_kind,valid_until)
		VALUES ('auth-2',2,'artifact',$1,'n2','p2','tombstone','public','\x00','art-2','tombstone1','vod',NOW() + INTERVAL '1 day')`, f.tenant)
	f.exec(`INSERT INTO foghorn.operator_asset_restores(tenant_id,artifact_hash,sha256,attempt_id,source_size_bytes,backend_id,
		previous_object_key,candidate_key,actor_user_id,expires_at)
		VALUES ($1,'restore1','00',$2,10,$3,'vod/x/restore1/a.mkv','vod/x/restore1/b.mkv','operator',NOW() + INTERVAL '1 hour')`, f.tenant, uuid.NewString(), f.backend)
	// A chapter whose row is gone: a recording's chapter of that ID takes the same hash again.
	f.exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,backend_id) VALUES ('rec1','dvr',$1,'recording',$2)`, f.tenant, f.backend)
	f.exec(`INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms) VALUES ('chapter-x','rec1','fixed_interval',0,1000)`)
	chapterHash := dvr.ChapterArtifactHash("chapter-x")
	for _, hash := range []string{"expired1", "chapter1", "authority1", "command1", "ledger1", "attempt1", "obligation1", "tombstone1", "restore1", chapterHash} {
		f.orphan(hash)
	}
	f.put("vod/"+f.tenant+"/foreign1/foreign1.mkv", f.old)

	vods, kept := f.dryRun("vod", f.tenant)
	// The signed deletion alone makes the objects a catalog tombstone: they never reach the reclaim check.
	if f.records["tombstone1"] != storageRecordTombstone {
		t.Fatalf("objects with only the catalog's signed deletion are %q, want %q", f.records["tombstone1"], storageRecordTombstone)
	}
	thumbs, keptThumbs := f.dryRun("thumbnails", "")
	if len(vods) != 0 || len(thumbs) != 0 {
		t.Fatalf("assets with a record listed for reclaim: vod %v thumbnails %v", vods, thumbs)
	}
	for hash, reason := range map[string]string{
		"authority1": "catalog authority", "command1": "creation command", "ledger1": "publication", "foreign1": "artifact row",
		"attempt1": "thumbnail", "obligation1": "thumbnail", "restore1": "operator restore",
		chapterHash: "chapter of a recording",
	} {
		if !strings.Contains(kept[hash], reason) {
			t.Fatalf("vod %s kept for %q, want %q (all %v)", hash, kept[hash], reason, kept)
		}
	}
	// The thumbnail attempt and obligation already give their thumbnails a record; the other holds keep them here.
	for hash, reason := range map[string]string{"authority1": "catalog authority", "command1": "creation command", "ledger1": "publication"} {
		if !strings.Contains(keptThumbs[hash], reason) {
			t.Fatalf("thumbnails %s kept for %q, want %q (all %v)", hash, keptThumbs[hash], reason, keptThumbs)
		}
	}
	for _, hash := range []string{"expired1", "chapter1"} {
		if _, listed := kept[hash]; listed {
			t.Fatalf("a retention-deleted asset reached the reclaim check: %s", kept[hash])
		}
	}

	// Naming such keys directly enqueues nothing.
	page, err := f.reclaim("vod", "vod/"+f.tenant+"/expired1/expired1.mov.dtsh")
	if err != nil {
		t.Fatal(err)
	}
	if page.GetAssets()[0].GetKeepReason() != "a Foghorn artifact row exists" {
		t.Fatalf("reclaim of a restorable recording's keys answered %v", page.GetAssets())
	}
	if queued := f.queued(); len(queued) != 0 {
		t.Fatalf("records with a hold enqueued %v", queued)
	}
}

// A failed or partial read keeps the objects: a directory listing, Commodore, the cluster list, and a cluster of
// another cell sharing the bucket.
func TestRecordsReclaimKeepsObjectsWhenAnyReadFails_RealPG(t *testing.T) {
	f := newReclaimFixture(t)
	vodKey, _ := f.orphan("orphan2")
	listKey, _ := f.orphan("listfail")
	f.orphan("catfail")
	f.store.failPrefix = "vod/" + f.tenant + "/listfail/"
	f.catalog.fail["catfail"] = true
	f.store.objects = append(f.store.objects, storage.ListedObject{Key: "vod/" + f.tenant + "/notime/notime.mkv", SizeBytes: 1})

	vods, kept := f.dryRun("vod", f.tenant)
	if len(vods) != 1 || vods["orphan2"] == nil {
		t.Fatalf("dry run lists %v, want only orphan2", vods)
	}
	if kept["listfail"] != "the asset's directory could not be listed" || !strings.Contains(kept["catfail"], "Commodore could not be asked") ||
		kept["notime"] != "an object has no modification time" {
		t.Fatalf("keep reasons %v", kept)
	}
	if page, err := f.reclaim("vod", listKey); err != nil || page.GetAssets()[0].GetKeepReason() == "" {
		t.Fatalf("reclaim through a failing listing: %v %v", page, err)
	}

	f.clusterErr = status.Error(codes.Unavailable, "quartermaster down")
	if _, kept := f.dryRun("vod", f.tenant); !strings.Contains(kept["orphan2"], "cluster list could not be read") {
		t.Fatalf("an unreadable cluster list kept %v", kept)
	}
	f.clusterErr = nil
	f.clusters = append(f.clusters, &quartermasterpb.InfrastructureCluster{ClusterId: "us-shared", CellId: "us", S3Bucket: "media-bucket", S3Prefix: "", S3PrefixPresent: true})
	if _, kept := f.dryRun("vod", f.tenant); !strings.Contains(kept["orphan2"], "cluster us-shared of cell us also stores in bucket media-bucket") {
		t.Fatalf("a bucket shared with another cell kept %v", kept)
	}
	if page, err := f.reclaim("vod", vodKey); err != nil || !strings.Contains(page.GetAssets()[0].GetKeepReason(), "us-shared") {
		t.Fatalf("reclaim on a shared bucket: %v %v", page, err)
	}
	f.clusters = f.clusters[:len(f.clusters)-1]
	previous := storageCatalogResolver
	storageCatalogResolver = func() catalogIdentifierResolver { return nil }
	if _, kept := f.dryRun("vod", f.tenant); !strings.Contains(kept["orphan2"], "Commodore is not connected") {
		t.Fatalf("no Commodore kept %v", kept)
	}
	storageCatalogResolver = previous
	if queued := f.queued(); len(queued) != 0 {
		t.Fatalf("failed reads enqueued %v", queued)
	}
}

// The reclaim removes only what the dry run listed: an asset whose objects changed since, or a partial list, stays;
// a reclaim names keys, and keys need a reclaim; recordings are never reclaimed.
func TestRecordsReclaimRemovesOnlyTheListedObjects_RealPG(t *testing.T) {
	f := newReclaimFixture(t)
	vodKey, thumbs := f.orphan("orphan3")
	page, err := f.reclaim("thumbnails", thumbs[:2]...)
	if err != nil || page.GetAssets()[0].GetKeepReason() != "the asset's objects changed since the dry run" {
		t.Fatalf("a partial list: %v %v", page, err)
	}
	f.put("vod/"+f.tenant+"/orphan3/orphan3.mov", f.old)
	if page, err = f.reclaim("vod", vodKey); err != nil || page.GetAssets()[0].GetKeepReason() != "the asset's objects changed since the dry run" {
		t.Fatalf("an object added since the dry run: %v %v", page, err)
	}
	for _, req := range []*foghornpb.AuditStorageAttemptsRequest{
		{Namespace: "vod", Records: true, Reclaim: true},
		{Namespace: "vod", Records: true, ReclaimKeys: []string{vodKey}},
		{Namespace: "dvr", Records: true, Reclaim: true, ReclaimKeys: []string{"dvr/" + f.tenant + "/s/rec/seg.ts"}},
		{Namespace: "vod", Records: true, Reclaim: true, ReclaimKeys: []string{thumbs[0]}},
		{Namespace: "vod", Records: true, Reclaim: true, ReclaimKeys: []string{vodKey, vodKey}},
		{Namespace: "thumbnails", TenantId: f.tenant, Records: true, Reclaim: true, ReclaimKeys: thumbs},
	} {
		if _, err := f.s.AuditStorageAttempts(diagnoseCtx("jwt", "operator", true), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("request %+v: %v, want InvalidArgument", req, err)
		}
	}
	if queued := f.queued(); len(queued) != 0 {
		t.Fatalf("refused reclaims enqueued %v", queued)
	}

	// An attempt left in a directory without a record goes with the rest of the directory.
	index, _ := f.orphan("orphan4")
	attempt := "vod/" + f.tenant + "/orphan4/orphan4.mov.att-1"
	f.put(attempt, f.old)
	vods, _ := f.dryRun("vod", f.tenant)
	want := []string{attempt, index}
	slices.Sort(want)
	got := slices.Clone(vods["orphan4"])
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("dry run lists %v for the directory with an attempt, want %v", got, want)
	}
	if page, err := f.reclaim("vod", want...); err != nil || len(page.GetAssets()[0].GetReclaimObjects()) != 2 {
		t.Fatalf("reclaim of a directory with an attempt: %v %v", page, err)
	}
	if queued := f.queued(); !slices.Equal(queued, want) {
		t.Fatalf("queued %v, want %v", queued, want)
	}
}
