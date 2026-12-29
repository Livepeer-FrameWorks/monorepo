package relay

import (
	"os"
	"path/filepath"
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// cacheReportDirs maps the storage directories that hold relay block caches
// to the asset type Foghorn knows them by.
var cacheReportDirs = []struct{ dir, assetType string }{
	{"vod", "vod"},
	{"clips", "clip"},
	{"upload", "upload"},
}

// ScanBlockCaches lists the relay block caches under basePath: one entry per
// <asset>.blocks directory with readable meta, naming the object its blocks
// are of and how many bytes of complete blocks it holds. Retired generations
// hold no current placement and are left out; a directory without readable
// meta is listed with total size 0, because its blocks are still bytes of the
// asset on this node.
func ScanBlockCaches(basePath string) []*ipcpb.RelayCachedAsset {
	if basePath == "" {
		return nil
	}
	var out []*ipcpb.RelayCachedAsset
	for _, root := range cacheReportDirs {
		dir := filepath.Join(basePath, root.dir)
		for _, pattern := range []string{filepath.Join(dir, "*.blocks"), filepath.Join(dir, "*", "*.blocks")} {
			found, err := filepath.Glob(pattern)
			if err != nil {
				continue
			}
			for _, blocksDir := range found {
				if IsRetiredBlockCache(blocksDir) {
					continue
				}
				if info, statErr := os.Stat(blocksDir); statErr != nil || !info.IsDir() {
					continue
				}
				asset := strings.TrimSuffix(blocksDir, ".blocks")
				hash := hashFromFile(filepath.Base(asset))
				if hash == "" {
					continue
				}
				entry := &ipcpb.RelayCachedAsset{AssetType: root.assetType, AssetHash: hash, CachedBytes: completeBlockBytes(blocksDir)}
				if meta, metaErr := NewBlockStore(asset, 0).LoadMeta(); metaErr == nil {
					if meta.TotalSize > 0 {
						entry.TotalSizeBytes = uint64(meta.TotalSize)
					}
					entry.Object = meta.Object
				}
				out = append(out, entry)
			}
		}
	}
	return out
}

// completeBlockBytes sums the complete block files in a .blocks directory.
func completeBlockBytes(dir string) uint64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var total uint64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".blk") {
			continue
		}
		if info, infoErr := e.Info(); infoErr == nil {
			total += uint64(info.Size()) //nolint:gosec // file sizes are non-negative
		}
	}
	return total
}
