//go:build schema_verify

package tenanterasure

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const cellStore = "backend-a"

// bucket is an object store in memory.
type bucket struct {
	objects map[string]bool
	uploads map[string]string
	refuse  string
	// versions are old versions by key; versionsHidden is a store that does not
	// list them.
	versions       map[string]bool
	versionsHidden bool
	// versioned is a bucket with versioning switched on.
	versioned bool
}

func (b *bucket) KeepsVersions(context.Context) (bool, error) { return b.versioned, nil }
func (b *bucket) VisitVersions(_ context.Context, prefix string, visit func(string)) error {
	if b.versionsHidden {
		return storage.ErrVersionsNotListed
	}
	for key := range b.versions {
		if strings.HasPrefix(key, prefix) {
			visit(key)
		}
	}
	return nil
}

func (b *bucket) Bucket() string { return "media-bucket" }
func (b *bucket) DeleteVersions(_ context.Context, prefix string) (int, error) {
	if b.versionsHidden {
		return 0, storage.ErrVersionsNotListed
	}
	n := 0
	for key := range b.versions {
		if strings.HasPrefix(key, prefix) {
			delete(b.versions, key)
			n++
		}
	}
	return n, nil
}

func (b *bucket) Delete(_ context.Context, key string) error { delete(b.objects, key); return nil }
func (b *bucket) DeletePrefix(_ context.Context, prefix string) (int, error) {
	if b.refuse != "" && strings.HasPrefix(prefix, b.refuse) {
		return 0, errors.New("access denied")
	}
	n := 0
	for key := range b.objects {
		if strings.HasPrefix(key, prefix) {
			delete(b.objects, key)
			n++
		}
	}
	return n, nil
}
func (b *bucket) ParseS3URL(url string) (string, error) { return url, nil }
func (b *bucket) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for key := range b.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}
func (b *bucket) ListMultipartUploads(_ context.Context, prefix string) ([]storage.OpenUpload, error) {
	var open []storage.OpenUpload
	for id, key := range b.uploads {
		if strings.HasPrefix(key, prefix) {
			open = append(open, storage.OpenUpload{Key: key, UploadID: id})
		}
	}
	return open, nil
}
func (b *bucket) AbortMultipartUpload(_ context.Context, _, id string) error {
	delete(b.uploads, id)
	return nil
}

// softDelete stands in for the delete calls of the gRPC server.
type softDelete struct{ db *sql.DB }

func (d softDelete) DeleteArtifact(ctx context.Context, tenantID, _, _, hash string) error {
	_, err := d.db.ExecContext(ctx, `UPDATE foghorn.artifacts SET status = 'deleted', updated_at = NOW() WHERE artifact_hash = $1 AND tenant_id = $2::uuid`, hash, tenantID)
	return err
}
func (softDelete) StopStreams(context.Context, string) error { return nil }

type cell struct {
	*Eraser
	db      *sql.DB
	bucket  *bucket
	offline map[string]bool
	left    []string
	// leftAt is when a node in left did, if Quartermaster knows it.
	leftAt map[string]time.Time
	// unreported are the nodes that Quartermaster never heard of from a cell.
	unreported []string
	sent       []string
	// unconfirmed is what the last pass wrote off.
	unconfirmed []Remaining
}

// newCell is a cell with two edge nodes and one node in a cluster that never
// served the tenant.
func newCell(t *testing.T) *cell {
	t.Helper()
	db := openCellDatabase(t)
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(nil) })
	mustExec(t, db, `INSERT INTO foghorn.cell_storage_identity (backend_id, bucket, endpoint, region, prefix) VALUES ($1, 'b', 'e', 'r', '') ON CONFLICT DO NOTHING`, cellStore)
	mustExec(t, db, `INSERT INTO foghorn.node_control_fence_counter (node_id, value) SELECT unnest(ARRAY['edge-1','edge-2','edge-3','stranger']), 4503599627370496`)
	c := &cell{db: db, bucket: &bucket{objects: map[string]bool{}, uploads: map[string]string{}, versions: map[string]bool{}}, offline: map[string]bool{}}
	c.Eraser = &Eraser{
		DB: db, Logger: logging.NewLogger(), Deleter: softDelete{db}, Objects: c.bucket,
		Cleaner: &artifacts.Cleaner{LocalCluster: "cluster-a", S3: c.bucket, LocalBackendID: cellStore},
		Nodes: func() (map[string]string, error) {
			return map[string]string{"edge-1": "cluster-a", "edge-2": "cluster-a", "stranger": "cluster-private"}, nil
		},
		Terminal: func(_ context.Context, nodes []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
			resp := &quartermasterpb.ListTerminalNodesResponse{TerminalAt: map[string]*timestamppb.Timestamp{}}
			for _, node := range nodes {
				if slices.Contains(c.left, node) {
					resp.NodeIds = append(resp.NodeIds, node)
					if at, known := c.leftAt[node]; known {
						resp.TerminalAt[node] = timestamppb.New(at)
					}
				}
				if slices.Contains(c.unreported, node) {
					resp.UnreportedNodeIds = append(resp.UnreportedNodeIds, node)
				}
			}
			return resp, nil
		},
		MayHold: func(_ context.Context, cluster, _ string) (bool, error) { return cluster == "cluster-a", nil },
		Send: func(node, _, hash string) error {
			if c.offline[node] {
				return errors.New("node not connected")
			}
			c.sent = append(c.sent, node+" "+hash)
			_, err := control.NewArtifactRepository().DeleteNodeArtifact(context.Background(), hash, node, 1<<41)
			return err
		},
	}
	return c
}

func (c *cell) artifact(t *testing.T, hash, kind, tenant string) {
	t.Helper()
	mustExec(t, c.db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name, format, backend_id, active_object_key, operator_retain_until)
		VALUES ($1::varchar, $2::varchar, $3::uuid, 'ready', 'show', 'mp4', $4, 'vod/' || $3::text || '/' || $1::text || '/file.mp4', NOW() + INTERVAL '1 year')`, hash, kind, tenant, cellStore)
	c.bucket.objects["vod/"+tenant+"/"+hash+"/file.mp4"] = true
	c.bucket.objects["thumbnails/"+hash+"/poster.jpg"] = true
}

func (c *cell) acknowledge(t *testing.T) {
	t.Helper()
	mustExec(t, c.db, `UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision`)
}

func (c *cell) uploadsExpire(t *testing.T) {
	t.Helper()
	mustExec(t, c.db, `UPDATE foghorn.tenant_erasures SET media_deleted_at = media_deleted_at - INTERVAL '31 minutes'`)
}

func (c *cell) pass(t *testing.T) []Remaining {
	t.Helper()
	result, err := c.Run(t.Context(), erasedTenant, "operator-1", false)
	if err != nil {
		t.Fatal(err)
	}
	c.unconfirmed = result.Unconfirmed
	return result.Remaining
}

func kinds(remaining []Remaining) []string {
	var out []string
	for _, r := range remaining {
		out = append(out, strings.TrimSuffix(r.Kind+" "+r.Name, " "))
	}
	return out
}

func expect(t *testing.T, remaining []Remaining, want ...string) {
	t.Helper()
	if got := kinds(remaining); !slices.Equal(got, want) {
		t.Fatalf("remaining = %+v, want %v", remaining, want)
	}
}

// A closed account's held artifact goes at once, but only after the catalog
// acknowledged the deletion and every node that can have it confirmed.
func TestErasureWaitsForCatalogAndNodesNotForRetention_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "held-video", "vod", erasedTenant)
	c.artifact(t, "other-video", "vod", otherTenant)
	mustExec(t, c.db, `UPDATE foghorn.artifacts SET status = 'deleted' WHERE artifact_hash = 'other-video'`)
	mustExec(t, c.db, `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned, last_seen_at) VALUES ('held-video', 'edge-2', true, NOW() - INTERVAL '30 days')`)
	c.offline["edge-2"] = true

	// A node's confirmation counts from the next pass on.
	expect(t, c.pass(t), "edge_copy edge-1", "edge_copy edge-2", "catalog")
	expect(t, c.pass(t), "edge_copy edge-2", "catalog")
	c.acknowledge(t)
	remaining := c.pass(t)
	expect(t, remaining, "edge_copy edge-2", "artifact_purge")
	if !strings.Contains(remaining[0].Detail, "not connected") {
		t.Errorf("detail = %q, want why the node was not reached", remaining[0].Detail)
	}
	if !c.bucket.objects["vod/"+erasedTenant+"/held-video/file.mp4"] {
		t.Error("the object went while a node still had a copy")
	}

	c.offline["edge-2"] = false
	expect(t, c.pass(t), "edge_copy edge-2", "artifact_purge")
	expect(t, c.pass(t), "upload")
	c.uploadsExpire(t)
	expect(t, c.pass(t))
	expect(t, c.pass(t))

	for key := range c.bucket.objects {
		if strings.Contains(key, erasedTenant) || strings.Contains(key, "held-video") {
			t.Errorf("%s stayed", key)
		}
	}
	if len(c.bucket.objects) != 2 {
		t.Errorf("the other tenant's objects changed: %v", c.bucket.objects)
	}
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash = 'other-video' AND tenant_id = $1::uuid`, otherTenant); n != 1 {
		t.Error("the other tenant's deleted video lost its retention")
	}
	for _, sent := range c.sent {
		if strings.HasPrefix(sent, "stranger") || strings.Contains(sent, "other-video") {
			t.Errorf("sent %q", sent)
		}
	}
}

// The wait for late uploads runs from the start and is named only once it is the
// last thing left: thumbnails are swept again before it, and copies come first.
func TestErasureNamesLateUploadsLast_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "video", "vod", erasedTenant)
	c.offline["edge-2"] = true
	c.pass(t)
	c.acknowledge(t)
	mustExec(t, c.db, `INSERT INTO foghorn.stream_cleanup_obligation (asset_key, tenant_id) VALUES ('stream-1', $1)`, erasedTenant)
	expect(t, c.pass(t), "edge_copy edge-2", "artifact_purge", "thumbnail")
	c.offline["edge-2"] = false
	c.pass(t)
	expect(t, c.pass(t), "thumbnail")
	mustExec(t, c.db, `UPDATE foghorn.stream_cleanup_obligation SET status = 'cleaned'`)
	expect(t, c.pass(t), "upload")
	c.uploadsExpire(t)
	expect(t, c.pass(t))
}

func TestErasureRefusesAnOpenAccount_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "video", "vod", erasedTenant)
	mustExec(t, c.db, `INSERT INTO foghorn.tenant_authority_projection (tenant_id, authority_version, lifecycle, billing_decision, billing_model, decision_reason, valid_until)
		VALUES ($1::uuid, 1, 'active', 'allow', 'postpaid', '', NOW() + INTERVAL '1 hour')`, erasedTenant)
	if _, err := c.Run(t.Context(), erasedTenant, "operator-1", false); !errors.Is(err, ErrTenantOpen) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.tenant_erasures`); n != 0 {
		t.Error("the refused erasure fenced the tenant")
	}
	// A closure is published as an inactive tenant; it does not say more.
	mustExec(t, c.db, `UPDATE foghorn.tenant_authority_projection SET lifecycle = 'inactive', billing_decision = 'inactive', decision_reason = 'tenant_inactive'`)
	expect(t, c.pass(t), "edge_copy edge-1", "edge_copy edge-2", "catalog")
}

// Objects and open uploads no row names count, and a storage error is no success.
func TestErasureSweepsWhatNoRowNames_RealPG(t *testing.T) {
	c := newCell(t)
	stream := "33333333-3333-4333-8333-333333333333"
	mustExec(t, c.db, `INSERT INTO foghorn.stream_cleanup_obligation (asset_key, tenant_id, status) VALUES ($1, $2, 'cleaned')`, stream, erasedTenant)
	c.bucket.objects["thumbnails/"+stream+"/v/1/poster.jpg"] = true
	c.bucket.objects["dvr/"+erasedTenant+"/show/lost/segment.ts"] = true
	c.bucket.objects["clips/"+otherTenant+"/show/a.mp4"] = true
	c.bucket.uploads["u1"] = "vod/" + erasedTenant + "/lost/file.mp4"
	c.bucket.uploads["u2"] = "vod/" + otherTenant + "/open/file.mp4"
	c.pass(t)
	c.uploadsExpire(t)
	c.bucket.refuse = "dvr/"
	expect(t, c.pass(t), "object dvr/"+erasedTenant+"/")
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.stream_cleanup_obligation`); n != 1 {
		t.Error("rows went while objects remained")
	}
	c.bucket.refuse = ""
	result, err := c.Run(t.Context(), erasedTenant, "operator-1", true)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, result.Remaining, "stream")
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.stream_cleanup_obligation`); n != 1 {
		t.Error("rows went while the catalog still deletes streams")
	}
	expect(t, c.pass(t))
	if len(c.bucket.objects) != 1 || len(c.bucket.uploads) != 1 {
		t.Errorf("left %v and %v, want the other tenant's", c.bucket.objects, c.bucket.uploads)
	}
}

// A registered node blocks however long it is away. One that was evicted or
// retired blocks no longer, and the result names it for every copy it did not
// confirm, with or without a copy on record.
func TestErasureWritesOffOnlyNodesThatLeft_RealPG(t *testing.T) {
	c := newCell(t)
	c.Nodes = func() (map[string]string, error) {
		return map[string]string{"edge-1": "cluster-a", "edge-2": "cluster-a", "edge-3": "cluster-a", "stranger": "cluster-private"}, nil
	}
	c.artifact(t, "video", "vod", erasedTenant)
	mustExec(t, c.db, `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned, last_seen_at) VALUES ('video', 'edge-2', true, NOW() - INTERVAL '90 days')`)
	c.offline["edge-2"], c.offline["edge-3"] = true, true
	c.pass(t)
	c.acknowledge(t)
	expect(t, c.pass(t), "edge_copy edge-2", "edge_copy edge-3", "artifact_purge")
	expect(t, c.unconfirmed)

	c.left = []string{"edge-1", "edge-2"}
	expect(t, c.pass(t), "edge_copy edge-3", "artifact_purge")
	expect(t, c.unconfirmed, "edge_copy edge-2")
	c.left = append(c.left, "edge-3")
	expect(t, c.pass(t), "upload")
	c.uploadsExpire(t)
	for range 2 {
		expect(t, c.pass(t))
		expect(t, c.unconfirmed, "edge_copy edge-2", "edge_copy edge-3")
	}
	if c.unconfirmed[0].Count != 1 || !strings.Contains(c.unconfirmed[0].Detail, "not confirmed") {
		t.Errorf("unconfirmed = %+v", c.unconfirmed)
	}
}

// Without an answer from Quartermaster no node is written off.
func TestErasureKeepsNodesWhenTheirStateIsUnknown_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "video", "vod", erasedTenant)
	c.offline["edge-2"] = true
	c.Terminal = func(context.Context, []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
		return nil, errors.New("quartermaster is away")
	}
	c.pass(t)
	c.acknowledge(t)
	remaining := c.pass(t)
	expect(t, remaining, "edge_copy edge-2", "artifact_purge")
	expect(t, c.unconfirmed)
	if !strings.Contains(remaining[0].Detail, "quartermaster is away") {
		t.Errorf("detail = %q, want why the node cannot be written off", remaining[0].Detail)
	}
}

func TestErasureDeletesOldVersionsOrNamesTheBucket_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "video", "vod", erasedTenant)
	old := "vod/" + erasedTenant + "/long-gone/file.mp4"
	c.bucket.versions[old], c.bucket.versions["thumbnails/video/poster.jpg"], c.bucket.versions["vod/"+otherTenant+"/a.mp4"] = true, true, true
	c.pass(t)
	c.acknowledge(t)
	c.pass(t)
	c.uploadsExpire(t)
	expect(t, c.pass(t))
	expect(t, c.unconfirmed)
	if len(c.bucket.versions) != 1 {
		t.Errorf("versions left: %v, want the other tenant's", c.bucket.versions)
	}

	c.bucket.versionsHidden = true
	expect(t, c.pass(t))
	expect(t, c.unconfirmed, "object_versions media-bucket")
}

// A thumbnail key names only its asset. An asset whose row is gone is found
// through the old versions under the account's own prefixes; what is left is
// reported.
func TestErasureFindsThumbnailVersionsOfPurgedAssets_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "shared-name", "vod", otherTenant)
	c.bucket.versioned = true
	for _, key := range []string{
		"clips/" + erasedTenant + "/show/old-clip.mp4", "dvr/" + erasedTenant + "/show/old-dvr/segments/1.ts", "vod/" + erasedTenant + "/old-vod/old-vod.mov",
		"vod/" + erasedTenant + "/shared-name/x.mp4",
		"thumbnails/old-clip/v/1/poster.jpg", "thumbnails/old-dvr/poster.jpg", "thumbnails/old-vod/.staging/a/poster.jpg",
		"thumbnails/shared-name/poster.jpg", "thumbnails/unknown/poster.jpg",
	} {
		c.bucket.versions[key] = true
	}
	c.pass(t)
	c.uploadsExpire(t)
	expect(t, c.pass(t))
	if want := map[string]bool{"thumbnails/shared-name/poster.jpg": true, "thumbnails/unknown/poster.jpg": true}; !maps.Equal(c.bucket.versions, want) {
		t.Errorf("versions left: %v, want %v", c.bucket.versions, want)
	}
	expect(t, c.unconfirmed, "thumbnail_versions media-bucket")
}

// Pointers and chapters have no delete call of their own.
func TestErasureDeletesPointersAndChapters_RealPG(t *testing.T) {
	c := newCell(t)
	c.artifact(t, "pointer", "clip", erasedTenant)
	mustExec(t, c.db, `UPDATE foghorn.artifacts SET federated_pointer = true, backend_id = NULL WHERE artifact_hash = 'pointer'`)
	c.artifact(t, "chapter", "vod", erasedTenant)
	mustExec(t, c.db, `UPDATE foghorn.artifacts SET origin_type = 'dvr_chapter' WHERE artifact_hash = 'chapter'`)
	c.Deleter = refusing{}
	expect(t, c.pass(t), "edge_copy edge-1", "edge_copy edge-2", "catalog", "artifact_purge")
	c.acknowledge(t)
	expect(t, c.pass(t), "upload")
	if !c.bucket.objects["vod/"+erasedTenant+"/pointer/file.mp4"] {
		t.Error("a pointer's deletion freed bytes by its key")
	}
}

type refusing struct{}

func (refusing) DeleteArtifact(context.Context, string, string, string, string) error {
	return errors.New("refused")
}
func (refusing) StopStreams(context.Context, string) error { return nil }

// Every table the registry finds the tenant in is empty afterwards, whatever
// rows point at each other.
func TestErasureLeavesNoRowOfTheRegistry_RealPG(t *testing.T) {
	c := newCell(t)
	for _, tenant := range []string{erasedTenant, otherTenant} {
		mustExec(t, c.db, `WITH session AS (
			INSERT INTO foghorn.ingest_sessions (tenant_id, node_id, stream_internal_name, connector_pid, start_trigger_uuid, started_at_unix_millis)
			VALUES ($1::uuid, 'edge-1', 'show-' || $1::text, 1, $1::text, 1) RETURNING id)
			INSERT INTO foghorn.processing_jobs (tenant_id, job_type, status) VALUES ($1::uuid, 'thumbnail', 'queued')`, tenant)
		mustExec(t, c.db, `INSERT INTO foghorn.tenant_trust_levels (tenant_id, account_unverified) VALUES ($1::uuid, false)`, tenant)
		mustExec(t, c.db, `INSERT INTO foghorn.staging_cleanup_queue (object_key) VALUES ('vod/' || $1::text || '/x')`, tenant)
	}
	c.pass(t)
	c.uploadsExpire(t)
	expect(t, c.pass(t))
	registry, err := erasure.Load("foghorn")
	if err != nil {
		t.Fatal(err)
	}
	for tenant, want := range map[string]int64{erasedTenant: 0, otherTenant: 4} {
		counts, err := erasure.Count(t.Context(), c.db, registry, tenant)
		if err != nil {
			t.Fatal(err)
		}
		var rows int64
		for _, table := range counts {
			rows += table.Deleted()
		}
		if rows != want {
			t.Errorf("tenant %s has %d rows, want %d", tenant, rows, want)
		}
	}
}

// Retention keeps the media it deleted until the customer's choice is confirmed.
// An erasure does not wait for that.
func TestErasureDeletesWhatRetentionHolds_RealPG(t *testing.T) {
	c := newCell(t)
	for hash, verdict := range map[string]any{"unanswered-video": nil, "kept-video": "keep"} {
		c.artifact(t, hash, "vod", erasedTenant)
		mustExec(t, c.db, `UPDATE foghorn.artifacts SET status = 'deleted', deletion_cause = 'retention', purge_verdict = $2 WHERE artifact_hash = $1`, hash, verdict)
	}
	c.artifact(t, "other-kept", "vod", otherTenant)
	mustExec(t, c.db, `UPDATE foghorn.artifacts SET status = 'deleted', deletion_cause = 'retention', purge_verdict = 'keep' WHERE artifact_hash = 'other-kept'`)

	unanswered := func() []string {
		rows, err := foghorndb.New(c.db).ListUnconfirmedRetentionPurges(t.Context(), foghorndb.ListUnconfirmedRetentionPurgesParams{RetentionInterval: "-1 hours", PageLimit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var hashes []string
		for _, row := range rows {
			hashes = append(hashes, row.ArtifactHash)
		}
		return hashes
	}
	if got := unanswered(); !slices.Equal(got, []string{"unanswered-video"}) {
		t.Fatalf("before the erasure Commodore is asked about %v", got)
	}
	c.pass(t)
	if got := unanswered(); len(got) != 0 {
		t.Errorf("Commodore is asked about %v of an account being erased", got)
	}
	c.acknowledge(t)
	c.pass(t)
	c.uploadsExpire(t)
	expect(t, c.pass(t))
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.artifacts WHERE tenant_id = $1::uuid`, erasedTenant); n != 0 {
		t.Errorf("%d rows stayed", n)
	}
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.artifacts WHERE tenant_id = $1::uuid`, otherTenant); n != 1 {
		t.Error("the other tenant lost a held video")
	}
	for key := range c.bucket.objects {
		if strings.Contains(key, "unanswered-video") || strings.Contains(key, "kept-video") {
			t.Errorf("%s stayed", key)
		}
	}
}
