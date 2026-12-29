package handlers

import (
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/relay"
)

// A node indexes the stored media only when what MistServer reads is that
// media: a whole local file of its size, or a relay cache fetched from its
// object at its size.
func TestIndexedMediaMismatchNamesMediaOfAnotherVersion(t *testing.T) {
	dir := t.TempDir()
	const key = "vod/tenant/hash/hash.mkv.att-2"
	file := filepath.Join(dir, "file.mkv")
	if err := os.WriteFile(file, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	cached := func(name string, meta relay.BlockMeta) string {
		path := filepath.Join(dir, name)
		if err := relay.NewBlockStore(path, 0).SaveMeta(&meta); err != nil {
			t.Fatal(err)
		}
		return path
	}
	unreadable := filepath.Join(dir, "broken.mkv")
	if err := os.MkdirAll(unreadable+".blocks", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relay.NewBlockStore(unreadable, 0).MetaPath(), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, key string
		size            uint64
		mismatch        bool
	}{
		{"whole file of the stored size", file, key, 100, false},
		{"whole file of another size", file, key, 60, true},
		{"whole file, size unknown", file, key, 0, false},
		{"relay cache of the stored object", cached("current.mkv", relay.BlockMeta{TotalSize: 100, Object: "https://s3.example/bucket/" + key}), key, 100, false},
		{"relay cache, virtual-hosted object", cached("hosted.mkv", relay.BlockMeta{TotalSize: 100, Object: "https://bucket.s3.example/" + key}), key, 100, false},
		{"relay cache of the previous object", cached("previous.mkv", relay.BlockMeta{TotalSize: 100, Object: "https://s3.example/bucket/vod/tenant/hash/hash.mkv.att-1"}), key, 100, true},
		{"relay cache of another size", cached("short.mkv", relay.BlockMeta{TotalSize: 60, Object: "https://s3.example/bucket/" + key}), key, 100, true},
		{"relay cache without object", cached("legacy.mkv", relay.BlockMeta{TotalSize: 100}), key, 100, false},
		{"unreadable relay cache", unreadable, key, 100, true},
		{"nothing local", filepath.Join(dir, "absent.mkv"), key, 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := indexedMediaMismatch(tc.path, tc.key, tc.size)
			if (reason != "") != tc.mismatch {
				t.Fatalf("mismatch %q, want a mismatch: %t", reason, tc.mismatch)
			}
		})
	}
}

func TestObjectNamesKeyMatchesWholePathSegments(t *testing.T) {
	for object, want := range map[string]bool{
		"https://s3.example/bucket/vod/t/h/h.mkv.att-2":   true,
		"https://s3.example/bucket/vod/t/h/h.mkv.att-22":  false,
		"https://s3.example/bucket/xvod/t/h/h.mkv.att-2":  false,
		"https://s3.example/bucket/vod%2Ft/h/h.mkv.att-2": true,
		"://broken": false,
	} {
		if got := objectNamesKey(object, "vod/t/h/h.mkv.att-2"); got != want {
			t.Errorf("%s names the key: %t, want %t", object, got, want)
		}
	}
}
