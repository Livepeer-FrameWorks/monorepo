package control

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// endedPublisherWindow is how far back a stop looks for ended sessions whose publisher may still be
// connected. A connected node's inventory stops such a publisher after ingestEndedSettleAfter, and a
// disconnected node's when it registers again, so an older session has no publisher left to stop.
const endedPublisherWindow = 15 * time.Minute

// EndedPublisher is an ended ingest session whose node may still hold its publisher.
type EndedPublisher struct {
	TenantID, StreamName, RuntimeName, NodeID, Generation, EndedReason string
}

// StopEndedPublishers tells the nodes of the tenant's recently ended sessions to stop their
// publishers. Empty names cover every stream of the tenant. Foghorn cannot tell from its own records
// whether such a publisher is still connected; the node can, and acts only while its local publisher
// is that exact generation.
func StopEndedPublishers(ctx context.Context, database *sql.DB, tenantID string, names []string, reason string, drain NodeIngestDrainFunc, logger logging.Logger) error {
	if names == nil {
		names = []string{}
	}
	rows, err := foghorndb.New(database).ListRecentlyEndedPublishers(ctx, foghorndb.ListRecentlyEndedPublishersParams{
		TenantID: tenantID, WindowSeconds: endedPublisherWindow.Seconds(), StreamNames: names,
	})
	if err != nil {
		return fmt.Errorf("list recently ended publishers: %w", err)
	}
	for _, row := range rows {
		StopEndedPublisher(ctx, EndedPublisher{
			TenantID: tenantID, StreamName: row.StreamInternalName, RuntimeName: row.RuntimeName,
			NodeID: row.NodeID, Generation: row.SessionID, EndedReason: row.EndedReason,
		}, reason, drain, logger)
	}
	return nil
}

// StopEndedPublisher sends one node the drain for an ended session. A failed send is only logged:
// the node lists a publisher it still holds in its next inventory, which stops it.
func StopEndedPublisher(ctx context.Context, publisher EndedPublisher, reason string, drain NodeIngestDrainFunc, logger logging.Logger) {
	fields := logging.Fields{
		"tenant_id": publisher.TenantID, "node_id": publisher.NodeID, "internal_name": publisher.StreamName,
		"ingest_generation": publisher.Generation, "ended_reason": publisher.EndedReason, "reason": reason,
	}
	if err := drain(ctx, publisher.NodeID, &ipcpb.DrainStreamRequest{
		RuntimeName: publisher.RuntimeName, Reason: reason, TenantId: publisher.TenantID,
		SourceGeneration: publisher.Generation, PriorOwnerSourceGeneration: publisher.Generation,
	}); err != nil {
		logger.WithError(err).WithFields(fields).Warn("Could not tell the node to stop the publisher of an ended session; its next inventory retries")
		return
	}
	logger.WithFields(fields).Info("Told the node to stop the publisher of an ended session if it still holds it")
}
