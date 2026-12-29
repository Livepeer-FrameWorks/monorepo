package artifactid

import (
	"testing"
	"time"
)

// The time in the hash is UTC wherever the service runs: other services compare it.
func TestMadeAtReadsWhatNewWrote(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("east", 9*3600)
	t.Cleanup(func() { time.Local = local })
	hash, err := New()
	if err != nil {
		t.Fatal(err)
	}
	at, ok := MadeAt(hash)
	if age := time.Since(at); !ok || age < 0 || age > time.Minute {
		t.Fatalf("MadeAt(%q) = %v, %v; want now", hash, at, ok)
	}
	for _, other := range []string{"", "video", "9b1f0c2d3e4f5a6b7c8d9e0f1a2b3c4d", "20261399000000aabbccddeeff0011", "20261201000000not-hexadecimal!"} {
		if at, ok := MadeAt(other); ok {
			t.Errorf("MadeAt(%q) = %v, want none", other, at)
		}
	}
}
