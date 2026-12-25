package quartermasterdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func (q *Queries) InfrastructureClusterExists(ctx context.Context, clusterID string) (bool, error) {
	var exists bool
	err := q.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1)",
		clusterID,
	).Scan(&exists)
	return exists, err
}

type UpsertInfrastructureNodeParams struct {
	NodeID, ClusterID, NodeName, NodeType string
	InternalIP, ExternalIP                *string
	WireguardIP, WireguardPublicKey       *string
	WireguardListenPort                   any
	Region, AvailabilityZone              *string
	Latitude, Longitude                   any
	CPUCores, MemoryGB, DiskGB            *int32
	Now                                   time.Time
	// Recorded is whether LockNodeMachineIdentity found the node in this
	// transaction.
	Recorded bool
}

type NodeMachineIdentityRow struct {
	ClusterID, Status, NodeName, NodeType string
	InternalIP, ExternalIP, WireguardIP   sql.NullString
	WireguardPublicKey                    sql.NullString
	WireguardListenPort                   sql.NullInt32
}

// LockNodeMachineIdentity reads what the registry holds a node to be and keeps
// it unchanged until the transaction ends.
func (q *Queries) LockNodeMachineIdentity(ctx context.Context, nodeID string) (NodeMachineIdentityRow, error) {
	var out NodeMachineIdentityRow
	err := q.db.QueryRowContext(ctx, `
		SELECT cluster_id, COALESCE(status, ''), node_name, node_type,
		       host(internal_ip), host(external_ip), host(wireguard_ip),
		       wireguard_public_key, wireguard_listen_port
		FROM quartermaster.infrastructure_nodes
		WHERE node_id = $1
		FOR UPDATE
	`, nodeID).Scan(&out.ClusterID, &out.Status, &out.NodeName, &out.NodeType,
		&out.InternalIP, &out.ExternalIP, &out.WireguardIP, &out.WireguardPublicKey, &out.WireguardListenPort)
	return out, err
}

const updateRecordedNode = `
		ON CONFLICT (node_id) DO UPDATE SET
			node_name             = EXCLUDED.node_name,
			node_type             = EXCLUDED.node_type,
			internal_ip           = COALESCE(EXCLUDED.internal_ip, quartermaster.infrastructure_nodes.internal_ip),
			external_ip           = COALESCE(EXCLUDED.external_ip, quartermaster.infrastructure_nodes.external_ip),
			wireguard_ip          = COALESCE(EXCLUDED.wireguard_ip, quartermaster.infrastructure_nodes.wireguard_ip),
			wireguard_public_key  = COALESCE(EXCLUDED.wireguard_public_key, quartermaster.infrastructure_nodes.wireguard_public_key),
			wireguard_listen_port = COALESCE(EXCLUDED.wireguard_listen_port, quartermaster.infrastructure_nodes.wireguard_listen_port),
			region                = COALESCE(EXCLUDED.region, quartermaster.infrastructure_nodes.region),
			availability_zone     = COALESCE(EXCLUDED.availability_zone, quartermaster.infrastructure_nodes.availability_zone),
			latitude              = COALESCE(EXCLUDED.latitude, quartermaster.infrastructure_nodes.latitude),
			longitude             = COALESCE(EXCLUDED.longitude, quartermaster.infrastructure_nodes.longitude),
			cpu_cores             = COALESCE(EXCLUDED.cpu_cores, quartermaster.infrastructure_nodes.cpu_cores),
			memory_gb             = COALESCE(EXCLUDED.memory_gb, quartermaster.infrastructure_nodes.memory_gb),
			disk_gb               = COALESCE(EXCLUDED.disk_gb, quartermaster.infrastructure_nodes.disk_gb),
			status                = 'active',
			updated_at            = EXCLUDED.updated_at
		WHERE quartermaster.infrastructure_nodes.cluster_id = EXCLUDED.cluster_id
		  AND COALESCE(quartermaster.infrastructure_nodes.status, '') NOT IN ('retired', 'evicted')
`

// UpsertInfrastructureNode registers a node, or registers it again in the
// cluster it is already in, and reports whether it wrote the row. It never
// moves a node to another cluster or returns an evicted or retired node to
// service, and it leaves a row alone that the caller did not lock and check
// first. The conflict clause checks the locked row, so concurrent
// registrations cannot bypass it. A node that was not recorded is only
// inserted, and yields to a conflict on any unique constraint: naming node_id
// alone lets a simultaneous insert fail on the (node_id, cluster_id) one.
func (q *Queries) UpsertInfrastructureNode(ctx context.Context, arg UpsertInfrastructureNodeParams) (bool, error) {
	onConflict := "ON CONFLICT DO NOTHING"
	if arg.Recorded {
		onConflict = updateRecordedNode
	}
	result, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_nodes (id, node_id, cluster_id, node_name, node_type,
		                                                internal_ip, external_ip, wireguard_ip, wireguard_public_key,
		                                                wireguard_listen_port,
		                                                region, availability_zone,
		                                                latitude, longitude,
		                                                cpu_cores, memory_gb, disk_gb, status,
		                                                enrollment_origin,
		                                                created_at, updated_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, 'active', 'runtime_enrolled', $17, $17)
	`+onConflict, arg.NodeID, arg.ClusterID, arg.NodeName, arg.NodeType, arg.InternalIP, arg.ExternalIP,
		arg.WireguardIP, arg.WireguardPublicKey, arg.WireguardListenPort, arg.Region, arg.AvailabilityZone,
		arg.Latitude, arg.Longitude, arg.CPUCores, arg.MemoryGB, arg.DiskGB, arg.Now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

type NodeFingerprintRow struct {
	TenantID, NodeID string
	PublicKeyEd25519 []byte
	Status           string
	ClusterActive    bool
	// Suspended covers the node's tenant and the owner of its cluster.
	Suspended bool
}

type NodeFingerprintLookup int

const (
	NodeFingerprintByMachineID NodeFingerprintLookup = iota
	NodeFingerprintByMACs
	NodeFingerprintBySeenIP
)

var ErrAmbiguousNodeFingerprint = errors.New("ambiguous node fingerprint")

// ResolveNodeFingerprint returns the node a fingerprint value belongs to. A
// machine ID or MAC match ignores node status and cluster state: the caller
// refuses an unusable node, which a filter here would turn into a miss that
// continues to a weaker identifier. An address can be shared or reassigned, so
// its lookup skips evicted and retired nodes, disabled clusters and suspended
// tenants; their state says nothing about another server at that address.
func (q *Queries) ResolveNodeFingerprint(ctx context.Context, kind NodeFingerprintLookup, value string) (NodeFingerprintRow, error) {
	predicate := "nf.fingerprint_machine_sha256 = $1"
	switch kind {
	case NodeFingerprintByMachineID:
	case NodeFingerprintByMACs:
		predicate = "nf.fingerprint_macs_sha256 = $1"
	case NodeFingerprintBySeenIP:
		row := q.db.QueryRowContext(ctx, `
			SELECT nf.tenant_id::text, nf.node_id, nf.node_identity_public_key_ed25519, COALESCE(n.status, ''), COALESCE(c.is_active, FALSE),
			tenant.operator_suspended_at IS NOT NULL OR owner.operator_suspended_at IS NOT NULL
			FROM quartermaster.node_fingerprints nf
			JOIN quartermaster.infrastructure_nodes n ON n.node_id = nf.node_id
			JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
		LEFT JOIN quartermaster.tenants tenant ON tenant.id = nf.tenant_id
		LEFT JOIN quartermaster.tenants owner ON owner.id = c.owner_tenant_id
			WHERE $1::inet = ANY(nf.seen_ips)
			  AND c.is_active = TRUE
			  AND COALESCE(n.status, '') NOT IN ('retired', 'evicted')
			  AND owner.operator_suspended_at IS NULL AND tenant.operator_suspended_at IS NULL
			ORDER BY nf.last_seen DESC, nf.node_id
			LIMIT 1
		`, value)
		var out NodeFingerprintRow
		err := row.Scan(&out.TenantID, &out.NodeID, &out.PublicKeyEd25519, &out.Status, &out.ClusterActive, &out.Suspended)
		return out, err
	default:
		return NodeFingerprintRow{}, fmt.Errorf("unsupported fingerprint lookup %d", kind)
	}
	rows, err := q.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT nf.tenant_id::text, nf.node_id, nf.node_identity_public_key_ed25519, COALESCE(n.status, ''), COALESCE(c.is_active, FALSE),
			tenant.operator_suspended_at IS NOT NULL OR owner.operator_suspended_at IS NOT NULL
		FROM quartermaster.node_fingerprints nf
		JOIN quartermaster.infrastructure_nodes n ON n.node_id = nf.node_id
		JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
		LEFT JOIN quartermaster.tenants tenant ON tenant.id = nf.tenant_id
		LEFT JOIN quartermaster.tenants owner ON owner.id = c.owner_tenant_id
		WHERE %s
		ORDER BY nf.node_id
		LIMIT 2
	`, predicate), value)
	if err != nil {
		return NodeFingerprintRow{}, err
	}
	defer rows.Close()

	var out NodeFingerprintRow
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return NodeFingerprintRow{}, err
		}
		return NodeFingerprintRow{}, sql.ErrNoRows
	}
	if err := rows.Scan(&out.TenantID, &out.NodeID, &out.PublicKeyEd25519, &out.Status, &out.ClusterActive, &out.Suspended); err != nil {
		return NodeFingerprintRow{}, err
	}
	if rows.Next() {
		return NodeFingerprintRow{}, fmt.Errorf("%w for %s", ErrAmbiguousNodeFingerprint, value)
	}
	if err := rows.Err(); err != nil {
		return NodeFingerprintRow{}, err
	}
	return out, nil
}

// UpsertFingerprintSeenIP records a registration: last_seen is its time and the
// last entry of seen_ips its address.
func (q *Queries) UpsertFingerprintSeenIP(ctx context.Context, nodeID, peerIP string) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.node_fingerprints
		SET last_seen = NOW(), seen_ips = array_append(array_remove(seen_ips, $1::inet), $1::inet)
		WHERE node_id = $2
	`, peerIP, nodeID)
	return err
}

type ClusterMeshConfigRow struct {
	CIDR sql.NullString
	Port sql.NullInt32
}

func (q *Queries) GetClusterMeshConfig(ctx context.Context, clusterID string) (ClusterMeshConfigRow, error) {
	var out ClusterMeshConfigRow
	err := q.db.QueryRowContext(ctx, `
		SELECT wg_mesh_cidr, wg_listen_port
		FROM quartermaster.infrastructure_clusters
		WHERE cluster_id = $1
	`, clusterID).Scan(&out.CIDR, &out.Port)
	return out, err
}
