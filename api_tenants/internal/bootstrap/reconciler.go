package bootstrap

import (
	"context"
	"errors"
	"fmt"

	"frameworks/api_tenants/internal/database/quartermasterdb"
)

// Reconcile applies the entire QuartermasterSection in dependency order. It
// runs against the caller-supplied executor — the cobra dispatcher opens an
// outer transaction and decides commit (apply) vs rollback (--dry-run). No
// reconciler in this package opens its own tx.
//
//  1. tenants                       — establishes alias→UUID mapping.
//  2. clusters                      — references owner_tenant via alias.
//  3. system_tenant_cluster_access  — depends on tenants + clusters being live.
//  4. nodes                         — references cluster_id.
//     machine services              — the platform services of those nodes.
//  5. ingress (TLS bundles, sites)  — references cluster_id and node_id.
//  6. service_registry              — references cluster_id, node_id; depends
//     on infrastructure_nodes for advertise_host.
//
// Running servers enroll nodes, register services and store health reports
// meanwhile. From phase 4 on, every write locks rows they need, so those
// phases use a fixed number of statements, and the mesh topology revision,
// which all of them bump, moves in the last statement.
//
// A phase failure short-circuits and returns the partial result for diagnostics
// plus the wrapping error. The caller is expected to roll back on any error
// regardless of partial progress.
type Sections struct {
	Tenants            Result
	Clusters           Result
	Nodes              Result
	MachineServices    Result
	Ingress            Result
	ServiceRegistry    Result
	SystemTenantAccess Result
}

type ReconcileOptions struct {
	GeoIPReader GeoIPLookup
}

// Reconcile is the single entrypoint the bootstrap binary calls. It is idempotent.
func Reconcile(ctx context.Context, exec DBTX, qm QuartermasterSection) (*Sections, error) {
	return ReconcileWithOptions(ctx, exec, qm, ReconcileOptions{})
}

func ReconcileWithOptions(ctx context.Context, exec DBTX, qm QuartermasterSection, opts ReconcileOptions) (*Sections, error) {
	if exec == nil {
		return nil, errors.New("Reconcile: nil executor")
	}
	out := &Sections{}

	aliases, tenantsRes, err := ReconcileTenants(ctx, exec, qm.SystemTenant, qm.Tenants)
	out.Tenants = tenantsRes
	if err != nil {
		return out, fmt.Errorf("tenants: %w", err)
	}

	clustersRes, err := ReconcileClusters(ctx, exec, qm.Clusters, aliases)
	out.Clusters = clustersRes
	if err != nil {
		return out, fmt.Errorf("clusters: %w", err)
	}

	accessRes, err := ReconcileSystemTenantClusterAccess(ctx, exec, qm.SystemTenantClusterAccess, aliases)
	out.SystemTenantAccess = accessRes
	if err != nil {
		return out, fmt.Errorf("system_tenant_cluster_access: %w", err)
	}

	queries := quartermasterdb.New(exec)
	if deferErr := queries.DeferMeshTopologyBump(ctx); deferErr != nil {
		return out, fmt.Errorf("defer mesh topology revision: %w", deferErr)
	}
	nodesRes, err := ReconcileNodesWithOptions(ctx, exec, qm.Nodes, NodeOptions(opts))
	out.Nodes = nodesRes
	if err != nil {
		return out, fmt.Errorf("nodes: %w", err)
	}

	servicesRes, err := ReconcileMachineServices(ctx, exec, qm.Nodes, qm.MachineServices)
	out.MachineServices = servicesRes
	if err != nil {
		return out, fmt.Errorf("machine_services: %w", err)
	}

	ingressRes, err := ReconcileIngress(ctx, exec, qm.Ingress)
	out.Ingress = ingressRes
	if err != nil {
		return out, fmt.Errorf("ingress: %w", err)
	}

	srRes, err := ReconcileManagedServiceRegistry(ctx, exec, qm.ServiceRegistry, qm.RegistryScope, qm.Clusters)
	out.ServiceRegistry = srRes
	if err != nil {
		return out, fmt.Errorf("service_registry: %w", err)
	}

	if err := queries.BumpDeferredMeshTopology(ctx); err != nil {
		return out, fmt.Errorf("mesh topology revision: %w", err)
	}

	return out, nil
}
