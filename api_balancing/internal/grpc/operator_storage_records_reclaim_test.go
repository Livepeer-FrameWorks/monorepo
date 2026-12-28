package grpc

import (
	"context"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type keyspaceS3Client struct{ fakeVodS3Client }

func (*keyspaceS3Client) BackendDescriptor() (bucket, endpoint, region, prefix string) {
	return "media-bucket", "https://s3.example", "eu", "eu-cell"
}

func TestStorageKeyspaceRefusalOnlyForBucketsOfCellsItDoesNotControl(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster *quartermasterpb.InfrastructureCluster
		refused string
	}{
		{"own cell", &quartermasterpb.InfrastructureCluster{ClusterId: "eu-2", CellId: "eu", S3Bucket: "media-bucket", S3PrefixPresent: true}, ""},
		{"controlled by this cell", &quartermasterpb.InfrastructureCluster{ClusterId: "private", CellId: "private", ControlCellId: "eu", S3Bucket: "media-bucket", S3Prefix: "eu-cell", S3PrefixPresent: true}, ""},
		{"other bucket", &quartermasterpb.InfrastructureCluster{ClusterId: "us", CellId: "us", S3Bucket: "us-bucket", S3PrefixPresent: true}, ""},
		{"other cell, disjoint prefix", &quartermasterpb.InfrastructureCluster{ClusterId: "us", CellId: "us", S3Bucket: "media-bucket", S3Prefix: "us-cell", S3PrefixPresent: true}, ""},
		{"other cell, bucket root", &quartermasterpb.InfrastructureCluster{ClusterId: "us", CellId: "us", S3Bucket: "media-bucket", S3PrefixPresent: true}, "cluster us of cell us"},
		{"other cell, prefix unknown", &quartermasterpb.InfrastructureCluster{ClusterId: "us", CellId: "us", S3Bucket: "media-bucket", S3Prefix: "us-cell"}, "cluster us of cell us"},
		{"other cell, nested prefix", &quartermasterpb.InfrastructureCluster{ClusterId: "us", CellId: "us", S3Bucket: "media-bucket", S3Prefix: "eu-cell/us", S3PrefixPresent: true}, "cluster us of cell us"},
		{"no cell id, other cluster", &quartermasterpb.InfrastructureCluster{ClusterId: "lone", S3Bucket: "media-bucket", S3PrefixPresent: true}, "cluster lone of cell lone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &FoghornGRPCServer{s3Client: &keyspaceS3Client{}}
			s.SetStorageKeyspaceClusters(func(context.Context, string) ([]*quartermasterpb.InfrastructureCluster, string, error) {
				return []*quartermasterpb.InfrastructureCluster{tc.cluster}, "", nil
			}, "eu")
			got, own := s.storageKeyspaceRefusal(context.Background())
			if (tc.refused == "") != (got == "") || !strings.Contains(got, tc.refused) {
				t.Fatalf("refusal %q, want %q", got, tc.refused)
			}
			// Clusters of this cell and those it controls keep their rows in this cell's database.
			ownCluster := tc.cluster.GetCellId() == "eu" || tc.cluster.GetControlCellId() == "eu"
			if tc.refused == "" && own[tc.cluster.GetClusterId()] != ownCluster {
				t.Fatalf("own clusters %v for %v", own, tc.cluster)
			}
		})
	}
}

// commodoreLookups refuses a deleted-artifact lookup for a key longer than an artifact hash, as a Commodore that
// predates the long-key answer does.
type commodoreLookups struct {
	known     map[string]string
	deletedBy map[string]string
}

func (c commodoreLookups) ResolveIdentifier(_ context.Context, id string) (*commodorepb.ResolveIdentifierResponse, error) {
	if kind, ok := c.known[id]; ok {
		return &commodorepb.ResolveIdentifierResponse{Found: true, IdentifierType: kind}, nil
	}
	return &commodorepb.ResolveIdentifierResponse{}, nil
}

func (c commodoreLookups) ResolveDeletedArtifact(_ context.Context, hash string) (*commodorepb.ResolveDeletedArtifactResponse, error) {
	if len(hash) > 32 {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash is required, at most 32 characters")
	}
	resp := &commodorepb.ResolveDeletedArtifactResponse{}
	if origin, ok := c.deletedBy[hash]; ok {
		resp.Deleted = append(resp.Deleted, &commodorepb.DeletedArtifact{Kind: "vod", OriginClusterId: origin})
	}
	return resp, nil
}

// A stream's thumbnails sit under its 36-character UUID, which names no artifact: only the stream lookup decides
// them. An artifact hash is also checked for a deletion by another cell.
func TestCatalogReasonAsksForDeletionsOnlyOfArtifactHashes(t *testing.T) {
	stream, gone := "0f6c5e1a-3d2b-4c8e-9f7a-1b2c3d4e5f60", "7d1e2f3a-4b5c-4d6e-8f70-819203a4b5c6"
	r := &storageRecordReclaim{ownClusters: map[string]bool{"eu-media": true}, catalog: commodoreLookups{
		known:     map[string]string{stream: "stream_id"},
		deletedBy: map[string]string{"remote1": "us-media", "purged1": "eu-media"},
	}}
	for key, want := range map[string]string{
		stream:    "Commodore knows the key as a stream_id",
		gone:      "",
		"remote1": "Commodore records the deletion of a vod by cluster us-media, whose cell may still restore it",
		"purged1": "",
		"orphan1": "",
	} {
		if got := r.catalogReason(context.Background(), key); got != want {
			t.Fatalf("catalog reason for %s = %q, want %q", key, got, want)
		}
	}
}
