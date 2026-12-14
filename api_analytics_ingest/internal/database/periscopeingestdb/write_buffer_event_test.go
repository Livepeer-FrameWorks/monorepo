package periscopeingestdb

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func writeViewerConnection(t *testing.T, ctx context.Context, origin any, row ViewerConnectionEventRow) {
	t.Helper()
	w, err := PrepareViewerConnectionEvent(WithRowOrigin(ctx, origin), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if err := w.Append(row); err != nil {
		t.Fatal(err)
	}
	if err := w.Send(); err != nil {
		t.Fatal(err)
	}
}

func viewerConnectionRow(eventID uuid.UUID, sessionID string) ViewerConnectionEventRow {
	return ViewerConnectionEventRow{
		EventID:   eventID,
		Timestamp: time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC),
		TenantID:  uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		SessionID: sessionID,
		EventType: "disconnect",
	}
}

func insertedRows(conn *fakeBufferConn, table string) int {
	n := 0
	for _, ins := range conn.inserts {
		if ins.table == table {
			n += len(ins.rows)
		}
	}
	return n
}

// Foghorn forwards a viewer trigger again when its acknowledgement was lost,
// for example a durable USER_END the edge resends through another Foghorn
// replica. Decklog gives both Kafka records the event id derived from the
// trigger's source id, but their bytes can differ, so their ingest_ids do.
// viewer_connection_events keeps one row per event id either way.
func TestWriteBufferDropsARepublishedViewerEventInTheSameBatch(t *testing.T) {
	conn := &fakeBufferConn{}
	buffer := testBuffer(conn)
	ctx := WithWriteBuffer(context.Background(), buffer)
	event := uuid.New()

	writeViewerConnection(t, ctx, &recordOrigin{identity: "first delivery"}, viewerConnectionRow(event, "s1"))
	writeViewerConnection(t, ctx, &recordOrigin{identity: "republished through another Foghorn"}, viewerConnectionRow(event, "s1"))
	writeViewerConnection(t, ctx, &recordOrigin{identity: "another viewer"}, viewerConnectionRow(uuid.New(), "s2"))

	if err := buffer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := insertedRows(conn, "viewer_connection_events"); got != 2 {
		t.Fatalf("inserted %d viewer_connection_events rows, want 2 (one per event id)", got)
	}
}

func TestWriteBufferDropsAViewerEventWhoseIDIsStored(t *testing.T) {
	event := uuid.New()
	conn := &fakeBufferConn{stored: map[uuid.UUID]bool{event: true}}
	buffer := testBuffer(conn)
	ctx := WithWriteBuffer(context.Background(), buffer)

	writeViewerConnection(t, ctx, &recordOrigin{identity: "republished in a later batch"}, viewerConnectionRow(event, "s1"))
	if err := buffer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := insertedRows(conn, "viewer_connection_events"); got != 0 {
		t.Fatalf("inserted %d viewer_connection_events rows for a stored event id, want 0", got)
	}
}
