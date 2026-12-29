package handlers

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"frameworks/api_sidecar/internal/relay"
)

// indexedMediaMismatch reports why the media this node indexes at mediaPath
// is not the stored media of objectKey and size, or "" when it is or the node
// cannot tell. MistServer reads a whole local file first, which is that media
// only at its size; else it reads the relay's block cache, which records the
// object it was fetched from. Without either it read the stored object the
// relay resolved, which Foghorn checks. size 0 or an empty objectKey leave that
// part unchecked.
func indexedMediaMismatch(mediaPath, objectKey string, size uint64) string {
	if info, err := os.Stat(mediaPath); err == nil && info.Mode().IsRegular() {
		if size > 0 && uint64(info.Size()) != size {
			return fmt.Sprintf("the node's media file holds %d bytes, the stored media %d", info.Size(), size)
		}
		return ""
	}
	meta, err := relay.NewBlockStore(mediaPath, 0).LoadMeta()
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "the node's relay cache of the media cannot be read: " + err.Error()
	}
	if size > 0 && meta.TotalSize > 0 && uint64(meta.TotalSize) != size {
		return fmt.Sprintf("the node's relay cache holds media of %d bytes, the stored media %d", meta.TotalSize, size)
	}
	if objectKey != "" && meta.Object != "" && !objectNamesKey(meta.Object, objectKey) {
		return "the node's relay cache was fetched from another stored object than " + objectKey
	}
	return ""
}

// objectNamesKey reports whether a relay object identity (scheme, host and
// path of a presigned storage URL) names the object key: the path ends with
// it, after the bucket in path-style addressing or the host's bucket in
// virtual-hosted addressing.
func objectNamesKey(object, key string) bool {
	u, err := url.Parse(object)
	if err != nil {
		return false
	}
	path := u.Path
	if unescaped, err := url.PathUnescape(u.EscapedPath()); err == nil {
		path = unescaped
	}
	return strings.HasSuffix(path, "/"+strings.TrimPrefix(key, "/"))
}
