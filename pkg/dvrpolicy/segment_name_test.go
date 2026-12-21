package dvrpolicy

import (
	"strings"
	"testing"
)

func TestValidSegmentName(t *testing.T) {
	for _, name := range []string{"51_67.ts", "1.ts", "29384756_3.m4s", "seg-1.ts", strings.Repeat("a", 200)} {
		if !ValidSegmentName(name) {
			t.Errorf("ValidSegmentName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"", ".", "..", ".hidden.ts", "../1.ts", "../../../../etc/cron.d/job", "/etc/passwd", "a/b.ts", `a\b.ts`,
		"1.ts\n/etc/passwd", "1.ts\r", "1.ts\x00", "1.ts?m3u8=x", "%2e%2e%2f1.ts", "a b.ts", "é.ts", strings.Repeat("a", 201),
	} {
		if ValidSegmentName(name) {
			t.Errorf("ValidSegmentName(%q) = true, want false", name)
		}
	}
}
