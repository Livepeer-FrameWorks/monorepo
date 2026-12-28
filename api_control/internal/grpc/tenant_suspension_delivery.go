package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_control/internal/database/commodoredb"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	suspensionSyncPending      = "pending"
	suspensionSyncRetrying     = "retrying"
	suspensionSyncSynchronized = "synchronized"

	tenantSuspensionRetryInterval   = 10 * time.Second
	tenantSuspensionDeliveryTimeout = 5 * time.Second
)

// tenantSuspensionReceiver is Quartermaster's side of a suspension delivery.
type tenantSuspensionReceiver interface {
	SetTenantOperatorSuspension(context.Context, *quartermasterpb.SetTenantOperatorSuspensionRequest) (*quartermasterpb.SetTenantOperatorSuspensionResponse, error)
}

// deliverTenantSuspension sends one numbered suspension state to Quartermaster
// and records its confirmation. The number keeps a late delivery from
// replacing a newer state on either side. It reports false when a newer change
// was made meanwhile, which has its own delivery.
func (s *CommodoreServer) deliverTenantSuspension(ctx context.Context, tenantID string, suspended bool, revision int64) (bool, error) {
	receiver := s.suspensionReceiver
	if receiver == nil && s.quartermasterClient != nil {
		receiver = s.quartermasterClient
	}
	if receiver == nil {
		return false, errors.New("quartermaster is unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, tenantSuspensionDeliveryTimeout)
	defer cancel()
	stored, err := receiver.SetTenantOperatorSuspension(callCtx, &quartermasterpb.SetTenantOperatorSuspensionRequest{TenantId: tenantID, Suspended: suspended, Revision: revision})
	queries := commodoredb.New(s.dbFor(ctx))
	switch {
	case status.Code(err) == codes.NotFound:
		// A tenant Quartermaster does not know has nothing to refuse there.
	case err != nil:
		return false, err
	case stored.GetSuspended() != suspended:
		// Quartermaster holds the other state under this number or a later one.
		// If this is still the current change here, it needs a higher number.
		if err = queries.AdvanceTenantSuspensionRevision(ctx, commodoredb.AdvanceTenantSuspensionRevisionParams{TenantID: tenantID, Revision: revision, NextRevision: stored.GetRevision() + 1}); err != nil {
			return false, fmt.Errorf("renumber tenant suspension: %w", err)
		}
		return false, fmt.Errorf("quartermaster holds a different state at revision %d", stored.GetRevision())
	}
	confirmed, err := queries.ConfirmTenantSuspension(ctx, commodoredb.ConfirmTenantSuspensionParams{TenantID: tenantID, Revision: revision})
	if err != nil {
		return false, fmt.Errorf("record tenant suspension delivery: %w", err)
	}
	return confirmed == 1, nil
}

// deliverTenantSuspensionNow delivers a committed change without waiting for
// the retry worker and reports whether Quartermaster holds the current state.
// It never fails the operator's call: the change is already durable here.
func (s *CommodoreServer) deliverTenantSuspensionNow(ctx context.Context, tenantID string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*tenantSuspensionDeliveryTimeout)
	defer cancel()
	log := s.logger.WithField("tenant_id", tenantID)
	delivery, err := commodoredb.New(s.dbFor(ctx)).GetTenantSuspensionDelivery(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		log.WithError(err).Warn("Read tenant suspension delivery")
		return false
	}
	if !delivery.Pending {
		return true
	}
	confirmed, err := s.deliverTenantSuspension(ctx, tenantID, delivery.Suspended, delivery.SuspensionRevision)
	if err != nil {
		s.recordTenantSuspensionFailure(ctx, tenantID, delivery.SuspensionRevision, err)
	}
	return confirmed
}

func (s *CommodoreServer) recordTenantSuspensionFailure(ctx context.Context, tenantID string, revision int64, cause error) {
	log := s.logger.WithField("tenant_id", tenantID)
	log.WithError(cause).Warn("Deliver tenant suspension")
	if err := commodoredb.New(s.dbFor(ctx)).RecordTenantSuspensionFailure(ctx, commodoredb.RecordTenantSuspensionFailureParams{TenantID: tenantID, Revision: revision, Failure: cause.Error()}); err != nil {
		log.WithError(err).Warn("Record tenant suspension retry")
	}
}

// runTenantSuspensionDeliveries retries undelivered suspension changes until
// shutdown.
func (s *CommodoreServer) runTenantSuspensionDeliveries(ctx context.Context) {
	ticker := time.NewTicker(tenantSuspensionRetryInterval)
	defer ticker.Stop()
	for {
		s.retryTenantSuspensionsOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// retryTenantSuspensionsOnce claims each due delivery on its own, so one that
// fails cannot hold up another tenant's.
func (s *CommodoreServer) retryTenantSuspensionsOnce(ctx context.Context) {
	queries := commodoredb.New(s.dbFor(ctx))
	for attempted := 0; attempted < 100 && ctx.Err() == nil; attempted++ {
		rows, err := queries.ClaimPendingTenantSuspensions(ctx)
		if err != nil {
			s.logger.WithError(err).Warn("Claim pending tenant suspensions")
			break
		}
		if len(rows) == 0 {
			break
		}
		if _, err = s.deliverTenantSuspension(ctx, rows[0].TenantID, rows[0].Suspended, rows[0].SuspensionRevision); err != nil {
			s.recordTenantSuspensionFailure(ctx, rows[0].TenantID, rows[0].SuspensionRevision, err)
		}
	}
	if s.metrics == nil || s.metrics.TenantSuspensionSyncFailures == nil {
		return
	}
	counts, err := queries.CountFailedTenantSuspensions(ctx)
	if err != nil {
		s.logger.WithError(err).Warn("Could not count failed tenant suspension deliveries; retaining last successful count")
		if s.metrics.TenantSuspensionSyncReadFailures != nil {
			s.metrics.TenantSuspensionSyncReadFailures.WithLabelValues().Inc()
		}
		return
	}
	s.metrics.TenantSuspensionSyncFailures.WithLabelValues().Set(float64(counts.Failed))
	if s.metrics.TenantSuspensionSyncRepeatedFailures != nil {
		s.metrics.TenantSuspensionSyncRepeatedFailures.WithLabelValues().Set(float64(counts.Repeated))
	}
}

// suspensionSyncState names the delivery of a tenant's latest suspension
// change. It is empty for a tenant that never had one.
func suspensionSyncState(state commodoredb.TenantAccountClosureState) string {
	switch {
	case !state.SuspendedAt.Valid && state.SuspensionRevision <= 1:
		return ""
	case state.QuartermasterSuspensionRevision >= state.SuspensionRevision:
		return suspensionSyncSynchronized
	case state.SuspensionSyncError != "":
		return suspensionSyncRetrying
	default:
		return suspensionSyncPending
	}
}
