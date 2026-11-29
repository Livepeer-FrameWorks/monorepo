package handlers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// A catch-up chunk can change more streams than one query can name.
func TestRetractStreamRuntimeBoundsStreamsPerQuery(t *testing.T) {
	conn := newFakeClickhouseConn()
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	batch, err := periscopeingestdb.PrepareStreamRuntime5m(context.Background(), h.clickhouse)
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.NewString()
	var changed []streamRuntimeSession
	for range streamReadMaxStreams + 1 {
		streamID := uuid.NewString()
		for range 2 {
			changed = append(changed, streamRuntimeSession{
				tenantID: tenantID, nodeID: "edge", clusterID: "media", streamID: streamID,
				endEventID: uuid.NewString(), startMS: 1000, endMS: 2000, versionMS: 3000,
			})
		}
	}
	if _, err := h.retractStreamRuntime(context.Background(), batch, changed); err != nil {
		t.Fatal(err)
	}
	named := map[string]int{}
	for _, q := range conn.queries {
		streams, ok := q.args[len(q.args)-1].([]string)
		if !ok {
			t.Fatalf("query on %s does not name its streams: %v", q.table, q.args)
		}
		if len(streams) > streamReadMaxStreams {
			t.Errorf("query on %s names %d streams, want at most %d", q.table, len(streams), streamReadMaxStreams)
		}
		for _, stream := range streams {
			named[q.table+stream]++
		}
	}
	if len(named) != 2*(streamReadMaxStreams+1) {
		t.Errorf("queries name %d table and stream pairs, want each of %d streams in both tables", len(named), streamReadMaxStreams+1)
	}
	for pair, times := range named {
		if times != 1 {
			t.Errorf("%s was queried %d times, want once", pair, times)
		}
	}
}

// Each batch reads from its own oldest session, so one long session does not
// widen the read of the others, and every stream is read from far enough back.
func TestStreamReadBatchesSeparateSessionAges(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	starts := map[tenantStream]int64{}
	add := func(name string, age time.Duration) {
		starts[tenantStream{"tenant", name}] = now.Add(-age).UnixMilli()
	}
	for _, limit := range streamReadAgeTiers {
		add("at "+limit.String(), limit)
		add("past "+limit.String(), limit+time.Millisecond)
	}
	add("new", 0)
	add("epoch", now.Sub(time.Unix(0, 0)))

	seen := map[tenantStream]bool{}
	batchOf := map[string]int{}
	batches := streamReadBatches(starts, now)
	for i, batch := range batches {
		if batch.fromMS < 0 {
			t.Errorf("batch %d reads from %d, before the epoch", i, batch.fromMS)
		}
		for _, stream := range batch.streams {
			seen[stream], batchOf[stream.streamID] = true, i
			if want := max(0, starts[stream]-streamReadMargin.Milliseconds()); batch.fromMS > want {
				t.Errorf("%s is read from %d, want %d or earlier", stream.streamID, batch.fromMS, want)
			}
		}
	}
	if len(seen) != len(starts) || len(batches) != len(streamReadAgeTiers)+1 {
		t.Fatalf("%d streams in %d batches, want %d in %d", len(seen), len(batches), len(starts), len(streamReadAgeTiers)+1)
	}
	for i, limit := range streamReadAgeTiers {
		if batchOf["at "+limit.String()] != i || batchOf["past "+limit.String()] != i+1 {
			t.Errorf("streams around the %s tier are in batches %d and %d, want %d and %d",
				limit, batchOf["at "+limit.String()], batchOf["past "+limit.String()], i, i+1)
		}
	}
}
