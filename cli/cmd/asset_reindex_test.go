package cmd

import (
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

func TestAssetReindexForceFlagRequestsAForcedRebuild(t *testing.T) {
	cmd := newAssetReindexCmd()
	if err := cmd.ParseFlags([]string{"--force"}); err != nil {
		t.Fatalf("parse --force: %v", err)
	}
	force, err := cmd.Flags().GetBool("force")
	if err != nil {
		t.Fatal(err)
	}
	identity := &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "hash"}
	request := assetReindexRequest(identity, force)
	if !request.GetForce() || request.GetTenantId() != "tenant" || request.GetArtifactHash() != "hash" {
		t.Fatalf("reindex request = %v, want a forced rebuild of tenant/hash", request)
	}
	if assetReindexRequest(identity, false).GetForce() {
		t.Fatal("a reindex without --force requested a forced rebuild")
	}
}
