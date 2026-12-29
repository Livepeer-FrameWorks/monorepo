//go:build schema_verify

package grpc

import (
	"context"
	"errors"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// A published repair tells the nodes to drop the previous version, named by
// the repaired size; a restore of the stored bytes leaves node copies alone.
func TestOperatorRepairDropsPreviousVersionOnNodes_RealPG(t *testing.T) {
	const stored, repaired = int64(1000), int64(1500)
	type replacement struct {
		hash, tenant string
		size         uint64
	}
	var sent []replacement
	previous := replaceNodeArtifactVersion
	replaceNodeArtifactVersion = func(_ context.Context, hash, tenantID string, size uint64, _ string) map[string]error {
		sent = append(sent, replacement{hash, tenantID, size})
		return map[string]error{"edge-gone": errors.New("node not connected")}
	}
	t.Cleanup(func() { replaceNodeArtifactVersion = previous })

	f := newRepairFixture(t, repaired)
	f.insertStoredVOD(t, "chapter", "vod", stored, "frozen", "edge-a")
	f.addEdgeCopy(t, "chapter", "edge-a", stored)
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
	if len(sent) != 1 || sent[0] != (replacement{"chapter", f.tenant, uint64(repaired)}) {
		t.Fatalf("previous-version drop = %+v", sent)
	}

	sent = nil
	f.store.size, f.store.completed = stored, false
	f.insertStoredVOD(t, "same", "vod", stored, "", "")
	plan, err = f.begin("same", stored, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.server.CompleteAssetRestore(diagnoseCtx("jwt", "operator", true),
		&foghornpb.CompleteAssetRestoreRequest{TenantId: f.tenant, ArtifactHash: "same", AttemptId: plan.GetAttemptId()}); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatalf("a restore of the stored bytes dropped node copies: %+v", sent)
	}
}
