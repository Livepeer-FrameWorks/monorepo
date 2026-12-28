package grpc

import (
	"context"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// startWorkers runs the server's background workers in workers, so the process can stop them before it closes the
// database pool they use.
func (s *QuartermasterServer) startWorkers(workers *fwserver.Workers, logger logging.Logger) {
	// Drain worker for quartermaster.service_event_outbox. SKIP LOCKED +
	// lease let this run safely on every Quartermaster replica.
	goBackground(workers, s.runMeshTopologyConfigWarmer)
	goBackground(workers, s.runServiceEventOutboxWorker)
	goBackground(workers, s.runMediaAuthorityRefreshOutboxWorker)
	goBackground(workers, s.runTenantPrivateBaseURLRepair)
	// Drain the Navigator custom-domain outbox so a Navigator outage at the
	// moment UpdateTenant lands can't leave QM saying the tenant has a
	// custom_domain while Navigator never spun up the verification + cert
	// lifecycle row.
	goBackground(workers, s.runNavigatorCustomDomainOutboxWorker)
	// Drain the Navigator tenant-alias outbox. Every subdomain-alias hand-off
	// (create/rename/tier change/cluster add-remove) is durable here, so a
	// Navigator outage can't lose the intent; per-tenant seq ordering keeps a
	// newer remove from overtaking an older ensure.
	goBackground(workers, s.runNavigatorTenantAliasOutboxWorker)
	// Backstop: periodically reconcile tenant intent against Navigator's
	// applied alias state and enqueue any missing/drifted transitions.
	goBackground(workers, s.runTenantAliasBackstop)
	goBackground(workers, s.runPrivateClusterControlCellReconciler)
	// Wake peer subscribers when the census a peer set is derived from changes.
	// It reads nothing while no cell is subscribed. Its context ends when the
	// process starts draining.
	workers.Go(func(context.Context) { s.RunPeerCensusWatcher(s.peerWatch.ctx, logger) })
	// Wake placement-membership subscribers when a cell's clusters or edge
	// admission change. It reads nothing while no cell is subscribed.
	workers.Go(func(context.Context) { s.RunPlacementMembershipWatcher(s.membershipWatch.ctx, logger) })
}
