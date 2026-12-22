package control

import "testing"

// A clip cut shorter than its requested range (the live buffer did not reach
// back that far) is judged by the cut Helmsman measured, not the request.
func TestClipCutSpanMs(t *testing.T) {
	for _, tc := range []struct {
		outputs     map[string]string
		start, stop int64
		want        int64
	}{
		{map[string]string{"duration_ms": "45000"}, 100, 220, 45000},
		{map[string]string{}, 100, 220, 120000},
		{map[string]string{"duration_ms": "x"}, 0, 0, 0},
	} {
		if got := clipCutSpanMs(tc.outputs, tc.start, tc.stop); got != tc.want {
			t.Errorf("clipCutSpanMs(%v, %d, %d) = %d, want %d", tc.outputs, tc.start, tc.stop, got, tc.want)
		}
	}
}
