package playbackdiag

import (
	"testing"
	"time"
)

// Outcomes are counted per stream, edge, kind, reason and key ID, can be
// read for one stream by either of its names and from a point in time, and
// fall out after the retention.
func TestRecorderCountsOutcomesPerStreamEdgeAndReason(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	r := New(Options{Retention: time.Hour, MaxSeries: 100, Now: func() time.Time { return now }})
	r.Record(Outcome{Stream: "live+abc", Node: "edge-1", Kind: KindDenial, Reason: "jwt-expired", Kid: "k1", At: now.Add(-50 * time.Minute)})
	r.Record(Outcome{Stream: "live+abc", Node: "edge-1", Kind: KindDenial, Reason: "jwt-expired", Kid: "k1", At: now.Add(-10 * time.Minute)})
	r.Record(Outcome{Stream: "live+abc", Node: "edge-1", Kind: KindDenial, Reason: "jwt-expired", Kid: "k1", At: now.Add(-9 * time.Minute)})
	r.Record(Outcome{Stream: "pbabc", Node: "edge-2", Kind: KindRefusal, Reason: "capacity", At: now.Add(-5 * time.Minute)})
	r.Record(Outcome{Stream: "live+other", Node: "edge-1", Kind: KindUseGrant, Reason: "use_grant", At: now.Add(-time.Minute)})
	r.Record(Outcome{Stream: "live+abc", Node: "edge-1", Kind: KindDenial, Reason: "jwt-expired", Kid: "k1", At: now.Add(-2 * time.Hour)})

	rows := r.Read([]string{"abc", "pbabc"}, now.Add(-15*time.Minute))
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the denial series and the refusal series", rows)
	}
	byReason := map[string]Row{}
	for _, row := range rows {
		byReason[row.Reason] = row
	}
	if d := byReason["jwt-expired"]; d.Count != 2 || d.Kid != "k1" || d.Node != "edge-1" || !d.Last.Equal(now.Add(-9*time.Minute)) {
		t.Fatalf("denial row = %+v, want 2 since the cut-off with kid k1 on edge-1", d)
	}
	if c := byReason["capacity"]; c.Count != 1 || c.Kind != KindRefusal || c.Node != "edge-2" {
		t.Fatalf("refusal row = %+v", c)
	}
	if all := r.Read(nil, time.Time{}); len(all) != 3 {
		t.Fatalf("all streams = %+v, want three series", all)
	}
	for _, row := range r.Read(nil, time.Time{}) {
		if row.Reason == "jwt-expired" && row.Count != 3 {
			t.Fatalf("the outcome older than the retention was kept: %+v", row)
		}
	}
}

// Memory is bounded: a new series beyond the limit is counted as dropped.
func TestRecorderBoundsItsSeries(t *testing.T) {
	now := time.Now()
	r := New(Options{Retention: time.Hour, MaxSeries: 2, Now: func() time.Time { return now }})
	for _, node := range []string{"a", "b", "c", "c"} {
		r.Record(Outcome{Stream: "live+x", Node: node, Kind: KindRefusal, Reason: "offline", At: now})
	}
	if rows := r.Read(nil, time.Time{}); len(rows) != 2 {
		t.Fatalf("kept %d series, want 2", len(rows))
	}
	if r.Dropped() != 2 {
		t.Fatalf("dropped = %d, want 2", r.Dropped())
	}
}
