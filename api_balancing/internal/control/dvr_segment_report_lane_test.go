package control

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var errReportQueryReleased = errors.New("report query released")

// heldReportConnector opens connections whose segment report queries hold
// their connection until release closes or the query's deadline passes. Any
// other query answers at once.
type heldReportConnector struct {
	release chan struct{}
	holding atomic.Int32
}

func (c *heldReportConnector) Connect(context.Context) (driver.Conn, error) {
	return &heldReportConn{c: c}, nil
}

func (c *heldReportConnector) Driver() driver.Driver { return heldReportDriver{} }

type heldReportDriver struct{}

func (heldReportDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use the connector")
}

type heldReportConn struct{ c *heldReportConnector }

func (*heldReportConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (*heldReportConn) Close() error                        { return nil }
func (*heldReportConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (conn *heldReportConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

func (conn *heldReportConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "GetDVROwnerTenant") {
		return nil, errReportQueryReleased
	}
	conn.c.holding.Add(1)
	defer conn.c.holding.Add(-1)
	select {
	case <-conn.c.release:
		return nil, errReportQueryReleased
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A backlog of segment reports, as an edge sends after a chapter reclaim or a
// reconnect, leaves foreground connections for playback and publishing, and a
// report's deadline does not run while the report waits for its turn.
func TestDVRSegmentReportBacklogLeavesForegroundConnections(t *testing.T) {
	foreground, _, _ := database.BulkheadConfigs()
	connector := &heldReportConnector{release: make(chan struct{})}
	conn := sql.OpenDB(connector)
	conn.SetMaxOpenConns(foreground.MaxOpenConns)
	prevDB, prevDeliveries := db, durableDeliveries
	db, durableDeliveries = conn, newDurableDeliveryTracker()

	const reports = 60
	stream := newAckRecordingStream(nil)
	stream.acks = make(chan *ipcpb.DurableDeliveryAck, reports)
	released := false
	t.Cleanup(func() {
		if !released {
			close(connector.release)
			awaitAcks(t, stream.acks, reports)
		}
		db, durableDeliveries = prevDB, prevDeliveries
		_ = conn.Close()
	})
	for i := range reports {
		segment := fmt.Sprintf("%d.ts", i)
		dispatchDurableDelivery(newControlWork(t.Context(), func() string { return "node" }), stream, "node-a", "row-"+segment, func() error {
			if i%2 == 0 {
				return processMarkDVRSegmentUploaded(&ipcpb.MarkDVRSegmentUploaded{DvrHash: "dvr", SegmentName: segment}, "node-a", logging.NewLogger())
			}
			return processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{DvrHash: "dvr", SegmentName: segment, WasUploaded: true}, "node-a", logging.NewLogger())
		})
	}

	deadline := time.Now().Add(2 * time.Second)
	for connector.holding.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	held := connector.holding.Load()
	if held == 0 {
		t.Fatal("no segment report reached the database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, execErr := db.ExecContext(ctx, "SELECT 1")
	if execErr != nil {
		t.Fatalf("segment reports hold %d of %d foreground connections; another request got: %v", held, foreground.MaxOpenConns, execErr)
	}

	close(connector.release)
	released = true
	for id, ack := range awaitAcks(t, stream.acks, reports) {
		if strings.Contains(ack.GetError(), context.DeadlineExceeded.Error()) {
			t.Fatalf("report %s spent its deadline waiting: %s", id, ack.GetError())
		}
	}
}
