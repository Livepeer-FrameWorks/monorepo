package relay

import (
	"path/filepath"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// peerSource is a resolution that reads the artifact from an origin node's
// relay: its URL names the artifact, not the version the node's file holds.
func peerSource(objectVersion string) *ResolveResult {
	return &ResolveResult{
		State:                ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		PeerRelayURL:         "https://edge-1/internal/artifact/vod/h.mkv",
		PeerRelayGrantID:     "grant",
		ExpectedSizeBytes:    16,
		CurrentSizeBytes:     16,
		CurrentObjectVersion: objectVersion,
	}
}

func storedVersion(key, objectVersion string) *ResolveResult {
	return &ResolveResult{
		State:                ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL:    "https://s3.example/bucket/" + key + "?X-Amz-Signature=s",
		ExpectedSizeBytes:    16,
		CurrentSizeBytes:     16,
		CurrentObjectVersion: objectVersion,
	}
}

// A block cache filled in part from one version of a chapter is never
// completed with the bytes of the next version of the same size: the file
// would be neither version. A peer-relay source names no stored object, and a
// cache filled from one records none, so the version Foghorn names keys the
// cache. A cache of a stored object keeps its blocks across a re-signed URL,
// and one recorded before Foghorn named versions keeps them for the same
// object.
func TestBlockCacheNeverMixesTwoVersionsOfTheSameSize(t *testing.T) {
	cases := []struct {
		name       string
		filled     *ResolveResult
		filledMeta string // recorded object, when not the filled source's identity
		next       *ResolveResult
		keepBlocks bool
	}{
		{name: "peer relay of each version", filled: peerSource("v1"), next: peerSource("v2")},
		{name: "unversioned peer relay, then the stored repaired object", filled: peerSource(""), next: storedVersion("vod/t/h/h.mkv.att-2", "v2")},
		{name: "peer relay of a version, then another stored object", filled: peerSource("v1"), next: storedVersion("vod/t/h/h.mkv.att-2", "v2")},
		{name: "stored object, then another stored object", filled: storedVersion("vod/t/h/h.mkv.att-1", "v1"), next: storedVersion("vod/t/h/h.mkv.att-2", "v2")},
		{name: "peer relay of a version, then the same version stored", filled: peerSource("v1"), next: storedVersion("vod/t/h/h.mkv.att-1", "v1"), keepBlocks: true},
		{name: "stored object, re-signed", filled: storedVersion("vod/t/h/h.mkv.att-1", "v1"), next: storedVersion("vod/t/h/h.mkv.att-1", "v1"), keepBlocks: true},
		{
			name: "cache recorded before versions, same object", filled: storedVersion("vod/t/h/h.mkv.att-1", ""),
			next: storedVersion("vod/t/h/h.mkv.att-1", "v1"), keepBlocks: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewBlockStore(filepath.Join(t.TempDir(), "h.mkv"), 8)
			if _, err := s.prepareMetaFixture("h", "mkv", tc.filled.objectIdentity(), 16); err != nil {
				t.Fatal(err)
			}
			if err := s.WriteBlock(0, []byte("PREVIOUS")); err != nil {
				t.Fatal(err)
			}
			if _, err := s.prepareMetaFixture("h", "mkv", tc.next.objectIdentity(), 16); err != nil {
				t.Fatal(err)
			}
			if s.HasBlock(0) != tc.keepBlocks {
				t.Fatalf("block of the filled source kept=%v, want %v (filled %q, next %q)",
					s.HasBlock(0), tc.keepBlocks, tc.filled.objectIdentity(), tc.next.objectIdentity())
			}
		})
	}
}
