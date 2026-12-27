package dtsh

import "os"

// OlderThanMedia reports whether the index at dtshPath was last written before
// the media file at mediaPath. Every writer of a node's media file indexes it
// after writing it, so such an index describes bytes the file no longer holds.
// A missing file of either kind is not reported as older.
func OlderThanMedia(dtshPath, mediaPath string) bool {
	index, err := os.Stat(dtshPath)
	if err != nil {
		return false
	}
	media, err := os.Stat(mediaPath)
	if err != nil || !media.Mode().IsRegular() {
		return false
	}
	return index.ModTime().Before(media.ModTime())
}
