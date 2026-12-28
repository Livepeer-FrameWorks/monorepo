package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	geobucket "frameworks/api_tenants/internal/geo"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
)

// GeoIPLookup is the small subset of the shared GeoIP reader used by bootstrap.
type GeoIPLookup interface {
	Lookup(ipStr string) *geoip.GeoData
}

type NodeOptions struct {
	GeoIPReader GeoIPLookup
}

// ReconcileNodes reconciles every Node row into
// quartermaster.infrastructure_nodes. Stable keys (fail loud on drift):
//
//   - node_id (cluster row pinned by node_id, since node_id is the table's
//     UNIQUE constraint),
//   - external_ip,
//   - wireguard.ip,
//   - wireguard.public_key.
//
// Mutable for GitOps-owned rows: cluster_id, node_name, node_type,
// wireguard.listen_port. Heartbeats / runtime status / mesh-revision columns
// are owned by the running node, not bootstrap; this reconciler must not touch
// them.
//
// enrollment_origin is set to "gitops_seed" on insert (cluster.yaml is the
// declarative source); existing rows keep whatever origin runtime enrollment
// stamped them with.
func ReconcileNodes(ctx context.Context, exec DBTX, nodes []Node) (Result, error) {
	return ReconcileNodesWithOptions(ctx, exec, nodes, NodeOptions{})
}

func ReconcileNodesWithOptions(ctx context.Context, exec DBTX, nodes []Node, opts NodeOptions) (Result, error) {
	if exec == nil {
		return Result{}, errors.New("ReconcileNodes: nil executor")
	}

	ids := make([]string, 0, len(nodes))
	seen := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if err := validateNode(n); err != nil {
			return Result{}, err
		}
		if _, dup := seen[n.ID]; dup {
			return Result{}, fmt.Errorf("node id %q duplicated", n.ID)
		}
		seen[n.ID] = struct{}{}
		ids = append(ids, n.ID)
	}
	if len(ids) == 0 {
		return Result{}, nil
	}
	queries := quartermasterdb.New(exec)
	rows, err := queries.ListBootstrapNodes(ctx, ids)
	if err != nil {
		return Result{}, fmt.Errorf("probe nodes: %w", err)
	}
	current := make(map[string]quartermasterdb.ListBootstrapNodesRow, len(rows))
	for _, row := range rows {
		current[row.NodeID] = row
	}

	res := Result{}
	var writes nodeWrites
	for _, n := range nodes {
		row, exists := current[n.ID]
		if !exists {
			writes.insert(n, opts)
			res.Created = append(res.Created, n.ID)
			continue
		}
		changed, err := writes.converge(n, row, opts)
		if err != nil {
			return Result{}, fmt.Errorf("node %q: %w", n.ID, err)
		}
		if changed {
			res.Updated = append(res.Updated, n.ID)
		} else {
			res.Noop = append(res.Noop, n.ID)
		}
	}
	if err := writes.apply(ctx, queries); err != nil {
		return Result{}, err
	}
	return res, nil
}

func validateNode(n Node) error {
	if n.ID == "" {
		return errors.New("node id required")
	}
	if n.ClusterID == "" {
		return fmt.Errorf("node %q: cluster_id required", n.ID)
	}
	switch n.Type {
	case "core", "edge":
	default:
		return fmt.Errorf("node %q: type must be \"core\" or \"edge\" (got %q)", n.ID, n.Type)
	}
	if n.ExternalIP == "" {
		return fmt.Errorf("node %q: external_ip required", n.ID)
	}
	if n.WireGuard.IP == "" {
		return fmt.Errorf("node %q: wireguard.ip required", n.ID)
	}
	if n.WireGuard.PublicKey == "" {
		return fmt.Errorf("node %q: wireguard.public_key required", n.ID)
	}
	return nil
}

// nodeWrites collects the rows one reconcile writes, so that each kind of
// write is a single statement whatever the number of nodes.
type nodeWrites struct {
	inserts quartermasterdb.InsertBootstrapNodesParams
	updates quartermasterdb.UpdateBootstrapNodesMutableFieldsParams
	moves   quartermasterdb.MoveBootstrapNodesParams
}

func (w *nodeWrites) insert(n Node, opts NodeOptions) {
	lat, lon := geoForNode(opts.GeoIPReader, n.ExternalIP)
	w.inserts.NodeIds = append(w.inserts.NodeIds, n.ID)
	w.inserts.ClusterIds = append(w.inserts.ClusterIds, n.ClusterID)
	w.inserts.NodeNames = append(w.inserts.NodeNames, n.ID)
	w.inserts.NodeTypes = append(w.inserts.NodeTypes, n.Type)
	w.inserts.ExternalIps = append(w.inserts.ExternalIps, n.ExternalIP)
	w.inserts.WireguardIps = append(w.inserts.WireguardIps, n.WireGuard.IP)
	w.inserts.WireguardPublicKeys = append(w.inserts.WireguardPublicKeys, n.WireGuard.PublicKey)
	w.inserts.WireguardListenPorts = append(w.inserts.WireguardListenPorts, int32(n.WireGuard.Port))
	w.inserts.Latitudes = append(w.inserts.Latitudes, coordinateText(lat))
	w.inserts.Longitudes = append(w.inserts.Longitudes, coordinateText(lon))
}

// converge records the writes that bring an existing row to the desired node
// and reports whether there are any.
func (w *nodeWrites) converge(n Node, current quartermasterdb.ListBootstrapNodesRow, opts NodeOptions) (bool, error) {
	if !sameHostIP(current.ExternalIp, n.ExternalIP) {
		return false, fmt.Errorf("external_ip drift: db=%q desired=%q; it is stable: to change it, provision the mesh and run `frameworks mesh wg record %s`", current.ExternalIp, n.ExternalIP, n.ID)
	}
	if !sameHostIP(current.WireguardIp, n.WireGuard.IP) {
		return false, fmt.Errorf("wireguard.ip drift: db=%q desired=%q; it is stable: to change it, provision the mesh and run `frameworks mesh wg record %s`", current.WireguardIp, n.WireGuard.IP, n.ID)
	}
	if current.WireguardPublicKey != n.WireGuard.PublicKey {
		return false, fmt.Errorf("wireguard.public_key drift: the recorded key is not the desired one; it is stable: to change it, provision the mesh and run `frameworks mesh wg record %s`", n.ID)
	}

	clusterMoved := current.ClusterID != n.ClusterID
	if clusterMoved {
		if !bootstrapOwnsNode(current.EnrollmentOrigin) {
			return false, fmt.Errorf("cluster_id drift: db=%q desired=%q enrollment_origin=%q (only gitops_seed/adopted_local nodes can be moved by bootstrap)", current.ClusterID, n.ClusterID, current.EnrollmentOrigin)
		}
		w.moves.NodeIds = append(w.moves.NodeIds, n.ID)
		w.moves.ToClusterIds = append(w.moves.ToClusterIds, n.ClusterID)
		w.moves.FromClusterIds = append(w.moves.FromClusterIds, current.ClusterID)
	}

	lat, lon := geoForNode(opts.GeoIPReader, n.ExternalIP)
	needsGeoBackfill := lat.Valid && lon.Valid && (!current.Latitude.Valid || !current.Longitude.Valid)
	if current.NodeName == n.ID && current.NodeType == n.Type && current.WireguardListenPort == int32(n.WireGuard.Port) && !needsGeoBackfill {
		return clusterMoved, nil
	}
	w.updates.NodeIds = append(w.updates.NodeIds, n.ID)
	w.updates.NodeNames = append(w.updates.NodeNames, n.ID)
	w.updates.NodeTypes = append(w.updates.NodeTypes, n.Type)
	w.updates.WireguardListenPorts = append(w.updates.WireguardListenPorts, int32(n.WireGuard.Port))
	w.updates.Latitudes = append(w.updates.Latitudes, coordinateText(lat))
	w.updates.Longitudes = append(w.updates.Longitudes, coordinateText(lon))
	return true, nil
}

func (w *nodeWrites) apply(ctx context.Context, queries *quartermasterdb.Queries) error {
	if len(w.inserts.NodeIds) > 0 {
		if err := queries.InsertBootstrapNodes(ctx, w.inserts); err != nil {
			return fmt.Errorf("insert nodes %v: %w", w.inserts.NodeIds, err)
		}
	}
	if len(w.moves.NodeIds) > 0 {
		if err := moveBootstrapOwnedNodeClusters(ctx, queries, w.moves); err != nil {
			return fmt.Errorf("move nodes %v: %w", w.moves.NodeIds, err)
		}
	}
	if len(w.updates.NodeIds) > 0 {
		if err := queries.UpdateBootstrapNodesMutableFields(ctx, w.updates); err != nil {
			return fmt.Errorf("update nodes %v: %w", w.updates.NodeIds, err)
		}
	}
	return nil
}

func coordinateText(value sql.NullFloat64) string {
	if !value.Valid {
		return ""
	}
	return strconv.FormatFloat(value.Float64, 'g', -1, 64)
}

func bootstrapOwnsNode(enrollmentOrigin string) bool {
	switch enrollmentOrigin {
	case "gitops_seed", "adopted_local":
		return true
	default:
		return false
	}
}

func moveBootstrapOwnedNodeClusters(ctx context.Context, queries *quartermasterdb.Queries, moves quartermasterdb.MoveBootstrapNodesParams) error {
	if err := queries.DeferBootstrapNodeClusterConstraints(ctx); err != nil {
		return fmt.Errorf("defer node cluster FKs: %w", err)
	}

	if err := queries.MoveBootstrapNodesServiceInstances(ctx, quartermasterdb.MoveBootstrapNodesServiceInstancesParams(moves)); err != nil {
		return fmt.Errorf("move service_instances cluster_id: %w", err)
	}

	if err := queries.MoveBootstrapNodesIngressSites(ctx, quartermasterdb.MoveBootstrapNodesIngressSitesParams(moves)); err != nil {
		return fmt.Errorf("move ingress_sites cluster_id: %w", err)
	}

	// Physical TLS bundles are node/FQDN-stable (bundle_id = physical-<fqdn>) but
	// their cluster_id owner moves with the node, mirroring ingress_sites. Without
	// this, the bundle keeps the old cluster while the re-rendered desired state
	// derives the new one under the same stable bundle_id, and ingress reconcile
	// hard-fails on bundle stable-key drift. Match by the node's physical ingress
	// sites (already moved above; the join is by tls_bundle_id, not cluster_id).
	if err := queries.MoveBootstrapNodesTLSBundles(ctx, quartermasterdb.MoveBootstrapNodesTLSBundlesParams(moves)); err != nil {
		return fmt.Errorf("move physical tls_bundles cluster_id: %w", err)
	}

	if err := queries.MoveBootstrapNodes(ctx, moves); err != nil {
		return fmt.Errorf("move infrastructure_nodes cluster_id: %w", err)
	}

	return nil
}

func geoForNode(reader GeoIPLookup, externalIP string) (sql.NullFloat64, sql.NullFloat64) {
	if reader == nil || externalIP == "" {
		return sql.NullFloat64{}, sql.NullFloat64{}
	}
	geo := reader.Lookup(externalIP)
	if geo == nil {
		return sql.NullFloat64{}, sql.NullFloat64{}
	}
	geobucket.BucketGeoData(geo)
	return sql.NullFloat64{Float64: geo.Latitude, Valid: true}, sql.NullFloat64{Float64: geo.Longitude, Valid: true}
}

func sameHostIP(a, b string) bool {
	na, okA := normalizeHostIP(a)
	nb, okB := normalizeHostIP(b)
	if !okA || !okB {
		return a == b
	}
	return na == nb
}

func normalizeHostIP(s string) (string, bool) {
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.String(), true
	}
	prefix, err := netip.ParsePrefix(s)
	if err != nil {
		return "", false
	}
	if prefix.Bits() != prefix.Addr().BitLen() {
		return prefix.String(), true
	}
	return prefix.Addr().String(), true
}
