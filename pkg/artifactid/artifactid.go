// Package artifactid makes and reads the hash that names a clip, a recording or
// a video. It starts with the time at which it was made.
package artifactid

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

const (
	madeAt      = "20060102150405"
	randomBytes = 8
)

// New returns a hash made now.
func New() (string, error) {
	random := make([]byte, randomBytes)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return time.Now().UTC().Format(madeAt) + hex.EncodeToString(random), nil
}

// MadeAt returns when New made the hash. Nothing of the artifact is older. It
// reports false for a hash of another form, such as a chapter's.
func MadeAt(hash string) (time.Time, bool) {
	if len(hash) != len(madeAt)+2*randomBytes {
		return time.Time{}, false
	}
	if _, err := hex.DecodeString(hash[len(madeAt):]); err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(madeAt, hash[:len(madeAt)])
	return at, err == nil
}
