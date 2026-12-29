//go:build schema_verify

package grpc

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// Every publish stores a new object, so a published repair and a restore of
// the stored size alike tell the nodes to drop the previous version, named by
// the published size and the published object.
func TestOperatorRepairDropsPreviousVersionOnNodes_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	type replacement struct {
		hash, tenant string
		size         uint64
		version      string
	}
	var sent []replacement
	previous := replaceNodeArtifactVersion
	replaceNodeArtifactVersion = func(_ context.Context, hash, tenantID string, size uint64, objectVersion string) map[string]error {
		sent = append(sent, replacement{hash, tenantID, size, objectVersion})
		return map[string]error{"edge-gone": errors.New("node not connected")}
	}
	t.Cleanup(func() { replaceNodeArtifactVersion = previous })

	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "chapter", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "chapter", "edge-a", stored)
	previousVersion := control.ObjectVersion(f.mediaKey(t, "chapter"))
	plan, err := f.begin("chapter", repaired, true)
	if err != nil {
		t.Fatal(err)
	}
	finish := &foghornpb.CompleteAssetRestoreRequest{TenantId: f.tenant, ArtifactHash: "chapter", AttemptId: plan.GetAttemptId()}
	result, err := f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true), finish)
	if err != nil {
		t.Fatal(err)
	}
	// The operator learns which nodes were not told.
	if failures := result.GetDropFailures(); len(failures) != 1 || failures[0].GetNodeId() != "edge-gone" {
		t.Fatalf("drop failures = %v, want the node that could not be told", failures)
	}
	if want := (replacement{"chapter", f.tenant, uint64(repaired), control.ObjectVersion(f.mediaKey(t, "chapter"))}); len(sent) != 1 ||
		sent[0] != want || want.version == previousVersion {
		t.Fatalf("previous-version drop = %+v, want %+v replacing object version %s", sent, want, previousVersion)
	}

	sent = nil
	f.store.size, f.store.completed = stored, false
	f.insertStoredVOD(t, "same", "vod", stored, "", "")
	previousVersion = control.ObjectVersion(f.mediaKey(t, "same"))
	plan, err = f.begin("same", stored, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true),
		&foghornpb.CompleteAssetRestoreRequest{TenantId: f.tenant, ArtifactHash: "same", AttemptId: plan.GetAttemptId()}); err != nil {
		t.Fatal(err)
	}
	// The restored bytes may differ from the stored object they replace, so
	// a copy or relay cache of the stored size is dropped too.
	if want := (replacement{"same", f.tenant, uint64(stored), control.ObjectVersion(f.mediaKey(t, "same"))}); len(sent) != 1 ||
		sent[0] != want || want.version == previousVersion {
		t.Fatalf("restore of the stored size told nodes %+v, want %+v replacing object version %s", sent, want, previousVersion)
	}
}
