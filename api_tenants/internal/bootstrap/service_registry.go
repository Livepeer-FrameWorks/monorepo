package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
)

// ReconcileServiceRegistry reconciles every ServiceRegistryEntry into
// quartermaster.services + quartermaster.service_instances. Stable instance
// key: (service_id, cluster_id, node_id, protocol, port). Drift on the stable
// tuple fails loud; advertise_host, health_endpoint, and metadata are mutable.
//
// Self-registering services (those that call BootstrapService at startup) are
// excluded by the renderer — see cli/pkg/clusterderive.SelfRegisters — so this
// reconciler only writes declarative rows for non-self-registering services.
// Metadata is whatever the manifest hands it; the reconciler does not enrich
// it from on-host state.
func ReconcileServiceRegistry(ctx context.Context, exec DBTX, entries []ServiceRegistryEntry) (Result, error) {
	if exec == nil {
		return Result{}, errors.New("ReconcileServiceRegistry: nil executor")
	}

	res, _, err := reconcileRegistryEntries(ctx, exec, entries)
	return res, err
}

// registryKey is the stable key of a service instance.
type registryKey struct {
	serviceID, clusterID, nodeID, protocol string
	port                                   int32
}

// reconcileRegistryEntries reads every row the entries name, decides in memory
// and writes each kind of change in one statement. It also returns the IDs of
// the instances the entries with a registry owner stand for, including the
// ones on evicted or retired nodes that it left alone.
func reconcileRegistryEntries(ctx context.Context, exec DBTX, entries []ServiceRegistryEntry) (Result, []string, error) {
	for _, e := range entries {
		if err := validateServiceEntry(e); err != nil {
			return Result{}, nil, err
		}
	}
	if len(entries) == 0 {
		return Result{}, nil, nil
	}
	queries := quartermasterdb.New(exec)
	serviceIDs, err := ensureServiceCatalog(ctx, queries, entries)
	if err != nil {
		return Result{}, nil, err
	}
	nodeIDs := make([]string, 0, len(entries))
	catalogIDs := make([]string, 0, len(serviceIDs))
	for _, e := range entries {
		nodeIDs = append(nodeIDs, e.NodeID)
	}
	for _, id := range serviceIDs {
		catalogIDs = append(catalogIDs, id)
	}
	slices.Sort(nodeIDs)
	slices.Sort(catalogIDs)
	nodeIDs, catalogIDs = slices.Compact(nodeIDs), slices.Compact(catalogIDs)

	nodeRows, err := queries.ListBootstrapNodeAdvertiseHosts(ctx, nodeIDs)
	if err != nil {
		return Result{}, nil, fmt.Errorf("probe nodes: %w", err)
	}
	nodes := make(map[string]quartermasterdb.ListBootstrapNodeAdvertiseHostsRow, len(nodeRows))
	for _, row := range nodeRows {
		nodes[row.NodeID] = row
	}
	instanceRows, err := queries.ListBootstrapServiceInstances(ctx, quartermasterdb.ListBootstrapServiceInstancesParams{NodeIds: nodeIDs, ServiceIds: catalogIDs})
	if err != nil {
		return Result{}, nil, fmt.Errorf("probe service_instances: %w", err)
	}
	instances := make(map[registryKey]quartermasterdb.ListBootstrapServiceInstancesRow, len(instanceRows))
	for _, row := range instanceRows {
		key := registryKey{row.ServiceID, row.ClusterID, row.NodeID, row.Protocol, row.Port}
		if _, newer := instances[key]; !newer {
			instances[key] = row
		}
	}

	// An instance declared more than once gets its last entry's values.
	last := make(map[registryKey]int, len(entries))
	keyOf := func(e ServiceRegistryEntry) registryKey {
		return registryKey{serviceIDs[e.ServiceName], e.ClusterID, e.NodeID, serviceEntryProtocol(e), int32(e.Port)}
	}
	for i, e := range entries {
		last[keyOf(e)] = i
	}

	res := Result{}
	var writes registryWrites
	var ownedIDs []string
	for i, e := range entries {
		key := keyOf(e)
		if last[key] != i {
			continue
		}
		advHost, terminal, nodeErr := nodeAdvertiseHost(nodes, e.ClusterID, e.NodeID)
		if nodeErr != nil {
			return Result{}, nil, fmt.Errorf("service %q: %w", e.ServiceName, nodeErr)
		}
		name := fmt.Sprintf("%s@%s/%s", e.ServiceName, e.NodeID, e.ClusterID)
		row, exists := instances[key]
		if exists && e.registryOwner != "" {
			ownedIDs = append(ownedIDs, row.ID)
		}
		if terminal {
			// A manifest that still names an evicted or retired node does not
			// return its services to operation.
			res.Noop = append(res.Noop, name)
			continue
		}
		metadataJSON, encodeErr := encodeMetadata(e.Metadata)
		if encodeErr != nil {
			return Result{}, nil, fmt.Errorf("service %q: encode metadata: %w", e.ServiceName, encodeErr)
		}
		if !exists {
			writes.insert(key, advHost, metadataJSON, e)
			res.Created = append(res.Created, name)
			continue
		}
		if e.registryOwner != "" && row.RegistryOwner != e.registryOwner {
			writes.claim(row, e)
		}
		if row.AdvertiseHost == advHost && row.HealthEndpoint == e.HealthEndpoint && jsonObjectEq(row.Metadata, metadataJSON) && row.Status != "stopped" && row.Status != "offline" {
			res.Noop = append(res.Noop, name)
			continue
		}
		writes.update(row.ID, advHost, metadataJSON, e)
		res.Updated = append(res.Updated, name)
	}
	insertedIDs, err := writes.apply(ctx, queries)
	if err != nil {
		return Result{}, nil, err
	}
	return res, append(ownedIDs, insertedIDs...), nil
}

// registryWrites collects the instance rows one reconcile writes.
type registryWrites struct {
	inserts quartermasterdb.InsertBootstrapServiceInstancesParams
	updates quartermasterdb.UpdateBootstrapServiceInstancesParams
	claims  quartermasterdb.ClaimManifestRegistryInstancesParams
	// claimNames holds the service of each claimed row, for errors.
	claimNames map[string]string
}

func (w *registryWrites) insert(key registryKey, advHost, metadataJSON string, e ServiceRegistryEntry) {
	// instance_id is UNIQUE in quartermaster.service_instances. Two rows
	// for the same (service, node) but different protocol or port are
	// legal under the row-level stable key, so the instance_id has to
	// distinguish them too — otherwise the second insert collides.
	instanceID := fmt.Sprintf("inst-%s-%s-%s-%d", e.ServiceName, e.NodeID, key.protocol, e.Port)
	w.inserts.InstanceIds = append(w.inserts.InstanceIds, instanceID)
	w.inserts.ClusterIds = append(w.inserts.ClusterIds, key.clusterID)
	w.inserts.NodeIds = append(w.inserts.NodeIds, key.nodeID)
	w.inserts.ServiceIds = append(w.inserts.ServiceIds, key.serviceID)
	w.inserts.Protocols = append(w.inserts.Protocols, key.protocol)
	w.inserts.AdvertiseHosts = append(w.inserts.AdvertiseHosts, advHost)
	w.inserts.HealthEndpoints = append(w.inserts.HealthEndpoints, e.HealthEndpoint)
	w.inserts.Ports = append(w.inserts.Ports, key.port)
	w.inserts.Metadata = append(w.inserts.Metadata, metadataJSON)
	w.inserts.RegistryOwners = append(w.inserts.RegistryOwners, e.registryOwner)
}

func (w *registryWrites) update(id, advHost, metadataJSON string, e ServiceRegistryEntry) {
	w.updates.Ids = append(w.updates.Ids, id)
	w.updates.AdvertiseHosts = append(w.updates.AdvertiseHosts, advHost)
	w.updates.HealthEndpoints = append(w.updates.HealthEndpoints, e.HealthEndpoint)
	w.updates.Metadata = append(w.updates.Metadata, metadataJSON)
}

func (w *registryWrites) claim(row quartermasterdb.ListBootstrapServiceInstancesRow, e ServiceRegistryEntry) {
	if w.claimNames == nil {
		w.claimNames = map[string]string{}
	}
	// One reconcile runs for one manifest, so every claim has the same owner.
	w.claims.Owner = e.registryOwner
	w.claims.Ids = append(w.claims.Ids, row.ID)
	w.claims.ClusterIds = append(w.claims.ClusterIds, e.ClusterID)
	w.claimNames[row.ID] = e.ServiceName
}

// apply returns the IDs of the inserted rows that have a registry owner.
func (w *registryWrites) apply(ctx context.Context, queries *quartermasterdb.Queries) ([]string, error) {
	if len(w.claims.Ids) > 0 {
		claimed, err := queries.ClaimManifestRegistryInstances(ctx, w.claims)
		if err != nil {
			return nil, fmt.Errorf("claim service_instances: %w", err)
		}
		for _, id := range w.claims.Ids {
			if !slices.Contains(claimed, id) {
				return nil, fmt.Errorf("service %q: service instance is owned by another manifest or a runtime registrar", w.claimNames[id])
			}
		}
	}
	if len(w.updates.Ids) > 0 {
		if err := queries.UpdateBootstrapServiceInstances(ctx, w.updates); err != nil {
			return nil, fmt.Errorf("update service_instances: %w", err)
		}
	}
	if len(w.inserts.InstanceIds) == 0 {
		return nil, nil
	}
	inserted, err := queries.InsertBootstrapServiceInstances(ctx, w.inserts)
	if err != nil {
		return nil, fmt.Errorf("insert service_instances: %w", err)
	}
	var owned []string
	for _, row := range inserted {
		if i := slices.Index(w.inserts.InstanceIds, row.InstanceID); i >= 0 && w.inserts.RegistryOwners[i] != "" {
			owned = append(owned, row.ID)
		}
	}
	return owned, nil
}

func validateServiceEntry(e ServiceRegistryEntry) error {
	if e.ServiceName == "" {
		return errors.New("service_name required")
	}
	if e.Type == "" {
		return fmt.Errorf("service %q: type required", e.ServiceName)
	}
	if e.ClusterID == "" {
		return fmt.Errorf("service %q: cluster_id required", e.ServiceName)
	}
	if e.NodeID == "" {
		return fmt.Errorf("service %q: node_id required", e.ServiceName)
	}
	if e.Port == 0 {
		return fmt.Errorf("service %q: port required", e.ServiceName)
	}
	return nil
}

// ensureServiceCatalog inserts or converges the catalog rows of the entries and
// returns the service_id per service name. A service that is both declared
// here and self-bootstrapping (purser) can create the same row through
// BootstrapService while this runs, so the insert keeps a concurrently
// committed row and the update then brings that row to the declared plane,
// type and protocol. A service declared more than once gets its last entry's
// values.
func ensureServiceCatalog(ctx context.Context, queries *quartermasterdb.Queries, entries []ServiceRegistryEntry) (map[string]string, error) {
	declared := make(map[string]ServiceRegistryEntry, len(entries))
	for _, e := range entries {
		declared[e.ServiceName] = e
	}
	names := slices.Sorted(maps.Keys(declared))
	rows, err := queries.ListBootstrapServiceCatalog(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("probe service catalog: %w", err)
	}
	serviceIDs := make(map[string]string, len(names))
	for _, row := range rows {
		if _, ok := declared[row.Name]; ok && serviceIDs[row.Name] == "" {
			serviceIDs[row.Name] = row.ServiceID
		}
		if _, ok := declared[row.ServiceID]; ok {
			serviceIDs[row.ServiceID] = row.ServiceID
		}
	}
	var inserts quartermasterdb.InsertBootstrapServiceCatalogParams
	var updates quartermasterdb.UpdateBootstrapServiceCatalogParams
	for _, name := range names {
		e := declared[name]
		id, exists := serviceIDs[name]
		if !exists {
			id = name
			serviceIDs[name] = id
			inserts.ServiceIds = append(inserts.ServiceIds, id)
			inserts.Names = append(inserts.Names, name)
			inserts.Planes = append(inserts.Planes, serviceEntryPlane(e))
			inserts.Types = append(inserts.Types, e.Type)
			inserts.Protocols = append(inserts.Protocols, serviceEntryProtocol(e))
		}
		updates.ServiceIds = append(updates.ServiceIds, id)
		updates.Names = append(updates.Names, name)
		updates.Planes = append(updates.Planes, serviceEntryPlane(e))
		updates.Types = append(updates.Types, e.Type)
		updates.Protocols = append(updates.Protocols, serviceEntryProtocol(e))
	}
	if len(inserts.ServiceIds) > 0 {
		if err := queries.InsertBootstrapServiceCatalog(ctx, inserts); err != nil {
			return nil, fmt.Errorf("insert service catalog: %w", err)
		}
	}
	if err := queries.UpdateBootstrapServiceCatalog(ctx, updates); err != nil {
		return nil, fmt.Errorf("update service catalog: %w", err)
	}
	return serviceIDs, nil
}

func serviceEntryProtocol(e ServiceRegistryEntry) string {
	if e.Protocol == "" {
		return "http"
	}
	return e.Protocol
}

func serviceEntryPlane(e ServiceRegistryEntry) string {
	if topology.IsInfraKind(e.Type) || e.Metadata["topology_provider"] == "infra" || e.Metadata["peer_only"] == "true" {
		return "infra"
	}
	return "control"
}

// nodeAdvertiseHost returns the node's WireGuard IP for use as advertise_host,
// the same convention BootstrapService uses when node_id is supplied, or
// reports that the node is evicted or retired. Fails loud if any other node
// lacks a registered mesh address.
func nodeAdvertiseHost(nodes map[string]quartermasterdb.ListBootstrapNodeAdvertiseHostsRow, clusterID, nodeID string) (string, bool, error) {
	row, ok := nodes[nodeID]
	if !ok {
		return "", false, fmt.Errorf("node %q not found (run nodes reconcile first)", nodeID)
	}
	if row.ClusterID != clusterID {
		return "", false, fmt.Errorf("node %q belongs to cluster %q, not %q", nodeID, row.ClusterID, clusterID)
	}
	if row.Terminal {
		return "", true, nil
	}
	if row.WireguardIp == "" {
		return "", false, fmt.Errorf("node %q has no wireguard_ip", nodeID)
	}
	return row.WireguardIp, false, nil
}

func validateRegistryScope(scope *ServiceRegistryScope, clusters []Cluster) error {
	if scope == nil {
		return nil
	}
	if scope.Owner == "" || strings.TrimSpace(scope.Owner) != scope.Owner || len(scope.Owner) > 100 || len(scope.Clusters) == 0 {
		return errors.New("registry_scope requires a non-empty owner and declared clusters")
	}
	seen := make(map[string]bool)
	for _, cluster := range scope.Clusters {
		if seen[cluster] || !slices.ContainsFunc(clusters, func(c Cluster) bool { return c.ID == cluster }) {
			return fmt.Errorf("registry_scope cluster %q is duplicated or absent from this manifest", cluster)
		}
		seen[cluster] = true
	}
	adopted := make(map[string]bool)
	for _, item := range scope.Adopt {
		if item.InstanceID == "" || item.ServiceName == "" || item.NodeID == "" || item.Protocol == "" || item.Port <= 0 || item.Port > 65535 || !seen[item.ClusterID] || adopted[item.InstanceID] {
			return errors.New("registry_scope adoption requires a unique instance and its exact service, scoped cluster, node, protocol and port")
		}
		adopted[item.InstanceID] = true
	}
	return nil
}

// ReconcileManagedServiceRegistry retires only an explicitly complete owner's
// inventory. The caller's transaction makes ownership, upserts and stops atomic.
func ReconcileManagedServiceRegistry(ctx context.Context, exec DBTX, entries []ServiceRegistryEntry, scope *ServiceRegistryScope, clusters []Cluster) (Result, error) {
	if err := validateRegistryScope(scope, clusters); err != nil {
		return Result{}, err
	}
	if scope == nil {
		return ReconcileServiceRegistry(ctx, exec, entries)
	}
	q := quartermasterdb.New(exec)
	if err := q.LockManifestRegistryOwner(ctx, scope.Owner); err != nil {
		return Result{}, err
	}
	if len(scope.Adopt) > 0 {
		params := quartermasterdb.AdoptLegacyManifestRegistryInstancesParams{Owner: scope.Owner}
		for _, item := range scope.Adopt {
			params.InstanceIds = append(params.InstanceIds, item.InstanceID)
			params.ServiceNames = append(params.ServiceNames, item.ServiceName)
			params.ClusterIds = append(params.ClusterIds, item.ClusterID)
			params.NodeIds = append(params.NodeIds, item.NodeID)
			params.Protocols = append(params.Protocols, item.Protocol)
			params.Ports = append(params.Ports, int32(item.Port))
		}
		adopted, err := q.AdoptLegacyManifestRegistryInstances(ctx, params)
		if err != nil {
			return Result{}, err
		}
		for _, item := range scope.Adopt {
			if !slices.Contains(adopted, item.InstanceID) {
				return Result{}, fmt.Errorf("legacy instance %q does not match adoption evidence or belongs to another registrar", item.InstanceID)
			}
		}
	}
	owned := append([]ServiceRegistryEntry(nil), entries...)
	for i := range owned {
		if slices.Contains(scope.Clusters, owned[i].ClusterID) {
			owned[i].registryOwner = scope.Owner
		}
	}
	result, desiredIDs, err := reconcileRegistryEntries(ctx, exec, owned)
	if err != nil || !scope.Complete {
		return result, err
	}
	if desiredIDs == nil {
		desiredIDs = []string{}
	}
	result.Stopped, err = q.StopRemovedManifestRegistryInstances(ctx, quartermasterdb.StopRemovedManifestRegistryInstancesParams{Owner: scope.Owner, ClusterIds: scope.Clusters, DesiredIds: desiredIDs})
	return result, err
}

func encodeMetadata(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func jsonObjectEq(a, b string) bool {
	var aa, bb map[string]any
	if err := json.Unmarshal([]byte(a), &aa); err != nil {
		return a == b
	}
	if err := json.Unmarshal([]byte(b), &bb); err != nil {
		return a == b
	}
	if len(aa) != len(bb) {
		return false
	}
	for k, va := range aa {
		vb, ok := bb[k]
		if !ok || fmt.Sprint(va) != fmt.Sprint(vb) {
			return false
		}
	}
	return true
}
