package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	// TenantSuspensionCheckInterval bounds how long the connected nodes of a
	// tenant outlive its suspension in Quartermaster.
	TenantSuspensionCheckInterval = 15 * time.Second
	tenantSuspensionReadTimeout   = 5 * time.Second
)

// tenantStateReader is Quartermaster's ValidateTenant.
type tenantStateReader interface {
	ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error)
}

// StartTenantSuspensionLoop ends the control connections of suspended tenants'
// own nodes. Quartermaster refuses those nodes when they register again, but
// says nothing about a connection that is already open. Every replica runs the
// loop for the connections it holds.
func StartTenantSuspensionLoop(ctx context.Context, interval time.Duration, log logging.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if quartermaster := servedClustersClient.Load(); quartermaster != nil {
				endSuspendedTenantNodes(ctx, quartermaster, log)
			}
		}
	}
}

// endSuspendedTenantNodes decides by the tenant a node is enrolled for, so
// platform nodes and nodes of other tenants on the same cluster stay. Only an
// answer that names a suspension ends a connection: an outage changes nothing.
func endSuspendedTenantNodes(ctx context.Context, quartermaster tenantStateReader, log logging.Logger) {
	if registry == nil {
		return
	}
	tenants := map[string]struct{}{}
	if db != nil {
		admitted, err := foghorndb.New(db).ListNodeAdmissionTenants(ctx)
		if err != nil {
			log.WithError(err).Warn("Could not list the tenants of saved node admissions")
		}
		for _, tenantID := range admitted {
			tenants[tenantID] = struct{}{}
		}
	}
	for _, c := range registeredConns() {
		tenants[c.ownerTenantID] = struct{}{}
	}
	// Another replica may hold the tenant's connections and have removed its
	// saved admissions already.
	for _, tenantID := range state.DefaultManager().NodeTenantIDs() {
		tenants[tenantID] = struct{}{}
	}
	for _, tenantID := range suspendedNodeTenants(time.Now()) {
		tenants[tenantID] = struct{}{}
	}
	delete(tenants, "")
	for tenantID := range tenants {
		readCtx, cancel := context.WithTimeout(ctx, tenantSuspensionReadTimeout)
		tenant, err := quartermaster.ValidateTenant(readCtx, tenantID, "")
		cancel()
		if err != nil {
			log.WithError(err).WithField("tenant_id", tenantID).Warn("Could not check a node tenant for a suspension")
			if nodeIdentityAuthorityUnavailable(err, true) {
				return
			}
			continue
		}
		if tenant.GetOperatorSuspended() {
			recordSuspendedTenant(tenantID)
			endTenantNodes(ctx, tenantID, log)
		} else {
			forgetSuspendedTenant(tenantID)
		}
	}
}

// endTenantNodes removes the saved admissions first, so a node that redials at
// once finds none. A registration that was already past Quartermaster's check
// can still save one or connect; the next pass ends it.
func endTenantNodes(ctx context.Context, tenantID string, log logging.Logger) {
	if db != nil {
		if _, err := foghorndb.New(db).DeleteTenantNodeAdmissions(ctx, tenantID); err != nil {
			incNodeAdmissionEvent("revoke", "failure")
			log.WithError(err).WithField("tenant_id", tenantID).Warn("Could not remove the saved node admissions of a suspended tenant")
		}
	}
	for nodeID, c := range registeredConns() {
		if c.ownerTenantID != tenantID {
			continue
		}
		log.WithFields(logging.Fields{"node_id": nodeID, "tenant_id": tenantID}).Warn("Closing the control stream of a suspended tenant's node")
		// An announced restart must not keep the node routable.
		state.DefaultManager().ClearNodePendingReconnect(nodeID)
		endDisownedConn(nodeID, c)
	}
}

func registeredConns() map[string]*conn {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return maps.Clone(registry.conns)
}

// refuseInactiveTenantAdmission keeps a saved admission from readmitting a node
// whose tenant the signed local authority shows as suspended or closed. The
// authority can arrive while Quartermaster is unreachable. A cell without an
// authority for the tenant has no such evidence.
func refuseInactiveTenantAdmission(ctx context.Context, tenantID string) error {
	store := localMediaAuthorityStore.Load()
	if store == nil {
		return nil
	}
	tenant, err := store.Tenant(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the node tenant's authority: %w", err)
	}
	if tenant.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		return errors.New("the node's tenant is not active")
	}
	return nil
}
