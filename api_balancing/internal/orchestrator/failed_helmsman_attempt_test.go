package orchestrator

import (
	"database/sql/driver"
	"fmt"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A failed attempt that sent only Helmsman ran no Mist update, so Mist follows
// once the node runs the target Helmsman, also on the cluster's only edge. An
// attempt that included Mist, or one a replica below update feature level 1
// started, may still run on the node, so Mist is not sent again by itself.
func TestFailedHelmsmanAttemptDoesNotBlockMistOrch(t *testing.T) {
	for name, tc := range map[string]struct {
		includesMist driver.Value
		lastError    string
		want         []string
	}{
		"Helmsman only, it did not reconnect": {false, control.HelmsmanReconnectFailure, []string{"edge-1: mist"}},
		"Helmsman only, its result failed":    {false, "helmsman: install failed", []string{"edge-1: mist"}},
		"with Mist":                           {true, "mist: reload failed", nil},
		"started by an older replica":         {nil, control.HelmsmanReconnectFailure, nil},
	} {
		for _, edges := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, %d edges", name, edges), func(t *testing.T) {
				nodes := []string{"edge-1", "edge-2"}[:edges]
				r := newRolloutOrch(t, manifestOrch("helmsman=v2", "mist=v2"), nodes...)
				r.db.report("edge-1", "helmsman", "v2")
				for _, other := range nodes[1:] {
					r.db.report(other, "helmsman", "v2")
					r.db.report(other, "mist", "v2")
				}
				failed := rolloutRowOrch{
					target: "stable:v1.2.3", phase: "failed", lastError: tc.lastError, expected: `{"helmsman":"v2"}`,
					attemptID: "a1", includesMist: tc.includesMist,
				}
				if tc.includesMist == true {
					failed.expected = `{"mist":"v2"}`
				}
				r.db.setRow("edge-1", failed)
				if got := r.pass(); !slices.Equal(got, tc.want) {
					t.Fatalf("delivered %q, want %q", got, tc.want)
				}
				if tc.want == nil && r.db.row("edge-1") != failed {
					t.Fatalf("state = %+v, want the failure kept", r.db.row("edge-1"))
				}
			})
		}
	}
}
