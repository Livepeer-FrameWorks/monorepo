package relay

import (
	"os"
	"path/filepath"
	"testing"
)

// Every block cache a node holds is reported with the size of the object its
// blocks are of, so Foghorn can tell a cache of a previous version from one
// of the current version and target the node when the artifact is replaced.
func TestScanBlockCachesReportsEveryCacheWithItsObjectSize(t *testing.T) {
	dir := t.TempDir()
	vod := NewBlockStore(filepath.Join(dir, "vod", "h1.mkv"), 8)
	if err := vod.SaveMeta(&BlockMeta{AssetHash: "h1", TotalSize: 4600, BlockSize: 8, Ext: ".mkv", Object: "https://s3/vod/h1.mkv.att-2"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0000000000.blk", "0000000001.blk"} {
		if err := os.WriteFile(filepath.Join(vod.Dir(), name), make([]byte, 8), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vod.Dir(), "0000000002.blk.tmp"), make([]byte, 3), 0o644); err != nil {
		t.Fatal(err)
	}
	clip := NewBlockStore(filepath.Join(dir, "clips", "stream+x", "c1.mp4"), 8)
	if err := clip.SaveMeta(&BlockMeta{AssetHash: "c1", TotalSize: 77, BlockSize: 8, Ext: ".mp4"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "vod", "h1.mkv.retired-123.blocks"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, c := range ScanBlockCaches(dir) {
		got[c.GetAssetType()+"/"+c.GetAssetHash()] = itoa(c.GetTotalSizeBytes()) + "/" + itoa(c.GetCachedBytes()) + "/" + c.GetObject()
	}
	want := map[string]string{
		"vod/h1":  "4600/16/https://s3/vod/h1.mkv.att-2",
		"clip/c1": "77/0/",
	}
	if len(got) != len(want) {
		t.Fatalf("caches = %v, want %v (retired generations left out)", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("cache %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}
