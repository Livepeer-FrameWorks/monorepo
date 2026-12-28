package dvr

import (
	"crypto/sha256"
	"encoding/hex"
)

// ChapterArtifactHash is the artifact hash of a chapter's finalized media. It
// follows from the chapter ID, so every attempt to finalize a chapter names the
// same artifact.
func ChapterArtifactHash(chapterID string) string {
	sum := sha256.Sum256([]byte("dvr_chapter:" + chapterID))
	return hex.EncodeToString(sum[:])[:32]
}
