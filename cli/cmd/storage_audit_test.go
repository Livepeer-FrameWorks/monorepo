package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStorageAuditReportsObjectsByBackend(t *testing.T) {
	report := storageAuditReport{objectIndex: make(map[string]int)}
	item := &foghornpb.AuditedStorageAttempt{TenantId: "tenant", ArtifactHash: "asset", Object: &foghornpb.InspectedStorageObject{
		Key: "vod/tenant/asset/asset.mkv.att-1", Role: "unattributed", SizeBytes: 5 << 30,
	}}
	page := &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", ScannedObjects: 15, Attempts: []*foghornpb.AuditedStorageAttempt{item}}
	appendStorageAuditPage(&report, "first", page)
	item.Object.Role = "enqueued"
	appendStorageAuditPage(&report, "owner", page)
	if len(report.Objects) != 1 || report.Objects[0].Role != "enqueued" || report.Objects[0].Service != "owner" {
		t.Fatalf("expected the known owner to replace unattributed storage evidence: %+v", report.Objects)
	}
	var body strings.Builder
	if err := writeStorageAudit(&body, report, true); err != nil || !strings.Contains(body.String(), `"size_bytes":5368709120`) {
		t.Fatalf("storage report lost large object size: %s (%v)", body.String(), err)
	}
}

// Record pages report an asset's objects page by page; the report adds them up per asset and per record class, and
// shows the purge-eligible date of a deleted record.
func TestStorageAuditMergesRecordAssetsAcrossPages(t *testing.T) {
	report := storageAuditReport{objectIndex: make(map[string]int)}
	eligible := timestamppb.New(time.Date(2027, 1, 3, 4, 5, 6, 0, time.UTC))
	appendStorageAuditPage(&report, "foghorn-us", &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", ScannedObjects: 500, Assets: []*foghornpb.AuditedStorageAsset{
		{TenantId: "tenant", AssetKey: "rec", Namespace: "dvr", Record: "deleted_awaiting_purge", Status: "deleted", ObjectCount: 400, SizeBytes: 4000, PurgeEligibleAt: eligible},
	}})
	appendStorageAuditPage(&report, "foghorn-us", &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", ScannedObjects: 101, Assets: []*foghornpb.AuditedStorageAsset{
		{TenantId: "tenant", AssetKey: "rec", Namespace: "dvr", Record: "deleted_awaiting_purge", Status: "deleted", ObjectCount: 100, SizeBytes: 1000, PurgeEligibleAt: eligible},
		{AssetKey: "stream", Namespace: "thumbnails", Record: "no_record", ObjectCount: 1, SizeBytes: 7, StagingObjectCount: 1, StagingSizeBytes: 7},
	}})
	var body strings.Builder
	if err := writeStorageAudit(&body, report, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"asset_key":"rec"`, `"object_count":500`, `"size_bytes":5000`, `"purge_eligible_at":"2027-01-03T04:05:06Z"`,
		`"deleted_awaiting_purge":{"assets":1,"objects":500,"bytes":5000}`, `"no_record":{"assets":1,"objects":1,"bytes":7}`, `"staging_object_count":1`} {
		if !strings.Contains(body.String(), want) {
			t.Fatalf("json report lacks %s:\n%s", want, body.String())
		}
	}
	body.Reset()
	if err := writeStorageAudit(&body, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deleted_awaiting_purge", "500 objects", "purge-eligible 2027-01-03T04:05:06Z", "dvr/rec", "no_record: 1 assets, 1 objects, 7 bytes"} {
		if !strings.Contains(body.String(), want) {
			t.Fatalf("text report lacks %q:\n%s", want, body.String())
		}
	}
}

// --records pages through dvr/, thumbnails/ and vod/ with the records audit and never asks it to reclaim.
func TestStorageAuditRecordsPagesEveryRecordNamespaceWithoutReclaim(t *testing.T) {
	report := storageAuditReport{Tenant: "tenant", objectIndex: make(map[string]int)}
	var requests []*foghornpb.AuditStorageAttemptsRequest
	audit := func(_ context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
		requests = append(requests, req)
		page := &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", ScannedObjects: 1}
		if req.GetNamespace() == "dvr" && req.GetCursor() == "" {
			page.NextCursor = "next"
		}
		return page, nil
	}
	if err := collectStorageRecords(context.Background(), audit, &report, "foghorn-eu", "jwt"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, req := range requests {
		if !req.GetRecords() || req.GetReclaim() || req.GetTenantId() != "tenant" {
			t.Fatalf("request %+v, want a records audit of the tenant without reclaim", req)
		}
		got = append(got, req.GetNamespace()+":"+req.GetCursor())
	}
	if strings.Join(got, ",") != "dvr:,dvr:next,thumbnails:,vod:" {
		t.Fatalf("requests %v", got)
	}
}

// The records audit names each stored index that does not describe its
// asset's media, with what it describes instead and the state of its rebuild,
// and counts the served indexes not verified yet or stored without a media
// identity.
func TestStorageAuditListsIndexesOfOtherMedia(t *testing.T) {
	report := storageAuditReport{objectIndex: map[string]int{}}
	next := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	appendStorageAuditPage(&report, "foghorn-eu", &foghornpb.AuditStorageAttemptsResponse{
		UnverifiedIndexes: 4, UnboundIndexes: 47,
		IndexProblems: []*foghornpb.AuditedMediaIndexProblem{
			{TenantId: "tenant", ArtifactHash: "chapter", ArtifactType: "vod", Kind: "duration", RepairState: "unrepaired", IndexServed: true,
				Problem: "stored index tracks end at 12778 ms, the media lasts 46800 ms"},
			{TenantId: "tenant", ArtifactHash: "clip", ArtifactType: "clip", Kind: "identity", RepairState: "repairing", RepairAttempts: 1,
				Problem: "stored index was built from media k.att-1, the asset's media is k.att-2", NextRepairAt: timestamppb.New(next)},
		},
	})
	var text strings.Builder
	if err := writeStorageAudit(&text, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"index duration   unrepaired   foghorn-eu  vod/chapter  tenant=tenant  served, 0 rebuilds: stored index tracks end at 12778 ms, the media lasts 46800 ms",
		"index identity   repairing    foghorn-eu  clip/clip  tenant=tenant  retired, 1 rebuilds  next rebuild 2026-12-27T12:00:00Z",
		"Stored indexes: 2 do not describe their media, 4 not verified yet, 47 stored without a media identity",
	} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("audit text lacks %q:\n%s", want, text.String())
		}
	}
	var body strings.Builder
	if err := writeStorageAudit(&body, report, true); err != nil || !strings.Contains(body.String(), `"kind":"identity"`) || !strings.Contains(body.String(), `"unbound_indexes":47`) {
		t.Fatalf("JSON audit lacks the index findings: %s (%v)", body.String(), err)
	}
}

// The records dry run lists every object of an asset without any record that Foghorn would reclaim, drops an asset
// that any page keeps, and names the list with a digest of its keys, sizes and modification times.
func TestStorageRecordsDryRunListsReclaimableObjectsWithADigest(t *testing.T) {
	old := timestamppb.New(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))
	object := func(key string, size int64) *foghornpb.InspectedStorageObject {
		return &foghornpb.InspectedStorageObject{Key: key, Role: "reclaimable", SizeBytes: size, ModifiedAt: old}
	}
	report := storageAuditReport{objectIndex: make(map[string]int)}
	appendStorageAuditPage(&report, "foghorn-eu", &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", Assets: []*foghornpb.AuditedStorageAsset{
		{AssetKey: "orphan", Namespace: "thumbnails", Record: "no_record", ObjectCount: 2, ReclaimObjects: []*foghornpb.InspectedStorageObject{
			object("thumbnails/orphan/v/t/poster.jpg", 10), object("thumbnails/orphan/v/t/sprite.jpg", 20)}},
		{AssetKey: "split", Namespace: "thumbnails", Record: "no_record", ObjectCount: 1, ReclaimObjects: []*foghornpb.InspectedStorageObject{
			object("thumbnails/split/poster.jpg", 5)}},
		{AssetKey: "live", Namespace: "thumbnails", Record: "live", ObjectCount: 1},
	}})
	appendStorageAuditPage(&report, "foghorn-eu", &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend", Assets: []*foghornpb.AuditedStorageAsset{
		{AssetKey: "split", Namespace: "thumbnails", Record: "no_record", ObjectCount: 1, KeepReason: "an object was written within the last 24 hours"},
		{AssetKey: "split", Namespace: "thumbnails", Record: "no_record", ObjectCount: 1, ReclaimObjects: []*foghornpb.InspectedStorageObject{
			object("thumbnails/split/poster.jpg", 5)}},
	}})
	if len(report.Reclaim) != 2 || report.Reclaim[0].Artifact != "orphan" || report.Reclaim[1].Artifact != "orphan" {
		t.Fatalf("reclaim list %+v, want only the orphan's two objects", report.Reclaim)
	}
	report.ReclaimDigest = storageReclaimDigest(report.Reclaim)
	reversed := []storageAuditObject{report.Reclaim[1], report.Reclaim[0]}
	if len(report.ReclaimDigest) != 16 || storageReclaimDigest(reversed) != report.ReclaimDigest {
		t.Fatalf("digest %q must not depend on listing order", report.ReclaimDigest)
	}
	changed := append([]storageAuditObject(nil), report.Reclaim...)
	later := changed[0].Modified.Add(time.Second)
	changed[0].Modified = &later
	if storageReclaimDigest(changed) == report.ReclaimDigest {
		t.Fatal("an object rewritten since the dry run must change the digest")
	}
	var body strings.Builder
	if err := writeStorageAudit(&body, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kept: an object was written within the last 24 hours", `"thumbnails/orphan/v/t/poster.jpg"`,
		"Reclaimable without any record: 1 assets, 2 objects, 30 bytes; remove them with --reclaim --confirm " + report.ReclaimDigest} {
		if !strings.Contains(body.String(), want) {
			t.Fatalf("text report lacks %q:\n%s", want, body.String())
		}
	}
}

// The reclaim sends the confirmed keys with whole assets per request, never more than Foghorn accepts in one.
func TestStorageRecordsReclaimSendsWholeAssetsPerRequest(t *testing.T) {
	var confirmed []storageAuditObject
	for asset, count := range map[string]int{"a": 600, "b": 600, "c": 3} {
		for i := range count {
			confirmed = append(confirmed, storageAuditObject{Backend: "backend", Namespace: "vod", Tenant: "tenant", Artifact: asset,
				Key: "vod/tenant/" + asset + "/" + strings.Repeat("x", i+1)})
		}
	}
	confirmed = append(confirmed, storageAuditObject{Backend: "backend", Namespace: "thumbnails", Artifact: "t", Key: "thumbnails/t/poster.jpg"})
	report := storageAuditReport{objectIndex: make(map[string]int)}
	var requests []*foghornpb.AuditStorageAttemptsRequest
	audit := func(_ context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
		requests = append(requests, req)
		return &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend"}, nil
	}
	if err := applyStorageRecordReclaim(context.Background(), audit, &report, "foghorn-eu", "jwt", confirmed); err != nil {
		t.Fatal(err)
	}
	var sent int
	for _, req := range requests {
		if !req.GetRecords() || !req.GetReclaim() || len(req.GetReclaimKeys()) > storageRecordReclaimBatch {
			t.Fatalf("request %s/ with %d keys, reclaim=%v", req.GetNamespace(), len(req.GetReclaimKeys()), req.GetReclaim())
		}
		assets := map[string]bool{}
		for _, key := range req.GetReclaimKeys() {
			assets[strings.Split(key, "/")[len(strings.Split(key, "/"))-2]] = true
		}
		for asset := range assets {
			for _, other := range requests {
				if other == req {
					continue
				}
				for _, key := range other.GetReclaimKeys() {
					if strings.Contains(key, "/"+asset+"/") && strings.HasPrefix(key, req.GetNamespace()+"/") {
						t.Fatalf("asset %s split across requests", asset)
					}
				}
			}
		}
		sent += len(req.GetReclaimKeys())
	}
	if sent != len(confirmed) || len(requests) != 3 {
		t.Fatalf("sent %d keys in %d requests, want %d keys in 3", sent, len(requests), len(confirmed))
	}
}

// --records --reclaim deletes nothing without the digest of a dry run, and the digest needs both flags.
func TestStorageRecordsReclaimNeedsTheDryRunDigest(t *testing.T) {
	for _, opts := range []storageAuditOptions{{records: true, reclaim: true}, {reclaim: true, confirm: "abc"}, {records: true, confirm: "abc"}} {
		cmd := newStorageCmd()
		cmd.SetContext(context.Background())
		if err := runStorageAudit(cmd, opts); err == nil || !strings.Contains(err.Error(), "--confirm <reclaim digest>") {
			t.Fatalf("options %+v: %v, want the confirmation refusal", opts, err)
		}
	}
}
