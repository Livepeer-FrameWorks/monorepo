package cmd

import (
	"strings"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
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
