package grpc

import (
	"context"

	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// startWorkers runs the server's background workers in workers, so the process can stop them before it closes the
// database pool they use. ctx is the server's build context, cancelled when shutdown starts.
func (s *PurserServer) startWorkers(ctx context.Context, workers *fwserver.Workers) {
	// Drain worker for purser.billing_event_outbox, so Decklog outages don't drop
	// billing/payment/subscription/x402 events. It runs on every Purser replica;
	// SKIP LOCKED + lease in the claim query distributes work safely without
	// leader election.
	workers.Go(s.runBillingOutboxWorker)
	workers.Go(s.runMediaAuthorityRefreshOutboxWorker)
	workers.Go(func(context.Context) { s.runOperatorGrantExpirySweep(ctx) })
	workers.Go(func(context.Context) { s.runFreeFallbackSweep(ctx) })
	workers.Go(func(context.Context) { s.runFreeFallbackNotices(ctx) })
}
