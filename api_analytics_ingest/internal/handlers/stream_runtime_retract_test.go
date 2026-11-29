package handlers

import (
	"context"
	"testing"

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
	for range streamRuntimeRetractStreams + 1 {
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
		if len(streams) > streamRuntimeRetractStreams {
			t.Errorf("query on %s names %d streams, want at most %d", q.table, len(streams), streamRuntimeRetractStreams)
		}
		for _, stream := range streams {
			named[q.table+stream]++
		}
	}
	if len(named) != 2*(streamRuntimeRetractStreams+1) {
		t.Errorf("queries name %d table and stream pairs, want each of %d streams in both tables", len(named), streamRuntimeRetractStreams+1)
	}
	for pair, times := range named {
		if times != 1 {
			t.Errorf("%s was queried %d times, want once", pair, times)
		}
	}
}
