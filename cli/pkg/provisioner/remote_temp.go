package provisioner

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync/atomic"
)

// remoteTempSeq numbers the names of one process when the random source is
// unavailable.
var remoteTempSeq atomic.Uint64

// remoteTempPath names a file under /tmp on a host for one upload. Several
// uploads to one host run at the same time, and the wall clock repeats within
// a microsecond on some systems, so the name is random, not the time.
func remoteTempPath(prefix, suffix string) string {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return fmt.Sprintf("/tmp/%s-%d-%d%s", prefix, os.Getpid(), remoteTempSeq.Add(1), suffix)
	}
	return fmt.Sprintf("/tmp/%s-%s%s", prefix, hex.EncodeToString(token[:]), suffix)
}
