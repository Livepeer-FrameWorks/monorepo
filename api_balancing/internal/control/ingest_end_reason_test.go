package control

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
)

func TestStreamEndReasonClassifiesEveryEndedReason(t *testing.T) {
	const (
		disconnected = publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED
		platform     = publicv1.StreamEndReason_STREAM_END_REASON_PLATFORM_ENDED
		replaced     = publicv1.StreamEndReason_STREAM_END_REASON_REPLACED
	)
	want := map[string]publicv1.StreamEndReason{
		"push_input_close":       disconnected,
		"stream_end_reaped":      disconnected,
		"runtime_absent":         disconnected,
		"stream_end":             disconnected,
		"superseded_pid_reuse":   replaced,
		"superseded_by_new_node": replaced,
		"superseded_buffer":      replaced,
		"node_lost":              platform,
		"absent_on_reregister":   platform,
		"placement_claim_lost":   platform,
		"admission_lapsed":       platform,
		"admission_abandoned":    platform,
		"projection_timeout":     platform,
		"projection_failed":      platform,
	}
	for reason, expected := range want {
		if got := StreamEndReason(reason); got != expected {
			t.Errorf("StreamEndReason(%q) = %v, want %v", reason, got, expected)
		}
	}
	if got := StreamEndReason(""); got != publicv1.StreamEndReason_STREAM_END_REASON_UNSPECIFIED {
		t.Errorf("an unrecorded reason = %v, want UNSPECIFIED", got)
	}

	// Every reason the SQL writes as a literal must be classified, so a new one cannot reach
	// tenants as UNSPECIFIED unnoticed.
	literal := regexp.MustCompile(`(?:ended_reason\s*=\s*|stale_reason\s*:=\s*)'([a-z_]+)'`)
	files, err := filepath.Glob("../database/queries/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("query files: %v %v", files, err)
	}
	files = append(files, "../../../pkg/database/sql/schema/foghorn.sql")
	seen := 0
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range literal.FindAllStringSubmatch(string(body), -1) {
			seen++
			if _, ok := want[match[1]]; !ok {
				t.Errorf("%s writes ended reason %q, which StreamEndReason does not classify", filepath.Base(file), match[1])
			}
		}
	}
	if seen == 0 {
		t.Fatal("found no ended_reason literals; the pattern no longer matches the SQL")
	}
}
