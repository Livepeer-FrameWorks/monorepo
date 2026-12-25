package quartermasterdb

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
)

type LockedEnrollmentTokenRow struct {
	ID                              string
	TenantID, ClusterID, ExpectedIP sql.NullString
	UsageLimit                      sql.NullInt32
	UsageCount                      int32
	ExpiresAt                       time.Time
	Metadata                        string
}

func (q *Queries) LockEdgeEnrollmentToken(ctx context.Context, tokenHash string) (LockedEnrollmentTokenRow, error) {
	var out LockedEnrollmentTokenRow
	err := q.db.QueryRowContext(ctx, `
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`, tokenHash).Scan(&out.ID, &out.TenantID, &out.ClusterID, &out.UsageLimit, &out.UsageCount, &out.ExpiresAt, &out.ExpectedIP)
	return out, err
}

func (q *Queries) LockInfrastructureEnrollmentToken(ctx context.Context, tokenHash string) (LockedEnrollmentTokenRow, error) {
	var out LockedEnrollmentTokenRow
	err := q.db.QueryRowContext(ctx, `
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text, COALESCE(metadata::text, '{}')
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'infrastructure_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`, tokenHash).Scan(&out.ID, &out.TenantID, &out.ClusterID, &out.UsageLimit, &out.UsageCount, &out.ExpiresAt, &out.ExpectedIP, &out.Metadata)
	return out, err
}

// TenantEdgeTokenLostOwner reports whether the token was issued for a tenant
// that no longer owns the token's cluster. created_by is NULL on tokens a
// service, platform operator or provider issued, which need no ownership; any
// other value counts as issued by the tenant. After LockClusterActive in the
// same transaction, the owner cannot change until that transaction ends.
func (q *Queries) TenantEdgeTokenLostOwner(ctx context.Context, tokenHash string) (bool, error) {
	var lost bool
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM quartermaster.bootstrap_tokens token
			LEFT JOIN quartermaster.infrastructure_clusters cluster ON cluster.cluster_id = token.cluster_id
			WHERE token.token_hash = $1
			  AND token.created_by IS NOT NULL
			  AND cluster.owner_tenant_id IS DISTINCT FROM token.tenant_id
		)
	`, tokenHash).Scan(&lost)
	return lost, err
}

// LockClusterActive reports whether a cluster is active and holds that answer
// until the transaction ends: FOR SHARE conflicts with an is_active update,
// which the KEY SHARE lock of a foreign-key check does not. Lock the cluster
// before the tenant, the order UpdateCluster uses.
func (q *Queries) LockClusterActive(ctx context.Context, clusterID string) (bool, error) {
	return scanActiveRow(q.db.QueryRowContext(ctx, `
		SELECT COALESCE(is_active, FALSE)
		FROM quartermaster.infrastructure_clusters
		WHERE cluster_id = $1
		FOR SHARE
	`, clusterID))
}

// LockTenantActive is LockClusterActive for a tenant.
func (q *Queries) LockTenantActive(ctx context.Context, tenantID string) (bool, error) {
	return scanActiveRow(q.db.QueryRowContext(ctx, `
		SELECT COALESCE(is_active, FALSE)
		FROM quartermaster.tenants
		WHERE id = $1::uuid
		FOR SHARE
	`, tenantID))
}

func scanActiveRow(row *sql.Row) (bool, error) {
	var active bool
	if err := row.Scan(&active); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return active, nil
}

// LockAnyTenantSuspended reports whether an operator suspended any of these
// tenants or the owner of any of these clusters, and holds that answer until
// the transaction ends: FOR SHARE conflicts with the suspension's update.
// Empty IDs are ignored.
func (q *Queries) LockAnyTenantSuspended(ctx context.Context, clusterIDs, tenantIDs []string) (bool, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT t.operator_suspended_at IS NOT NULL
		FROM quartermaster.tenants t
		JOIN (
			SELECT NULLIF(tenant_id, '')::uuid AS id FROM unnest($1::text[]) AS tenant_id
			UNION
			SELECT owner_tenant_id FROM quartermaster.infrastructure_clusters WHERE cluster_id = ANY($2::text[])
		) scope ON scope.id = t.id
		ORDER BY t.id
		FOR SHARE OF t
	`, pq.Array(tenantIDs), pq.Array(clusterIDs))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	anySuspended := false
	for rows.Next() {
		var suspended bool
		if err := rows.Scan(&suspended); err != nil {
			return false, err
		}
		anySuspended = anySuspended || suspended
	}
	return anySuspended, rows.Err()
}

type EdgeEnrollmentScopeRow struct {
	ClusterActive, TenantActive bool
}

// GetEdgeEnrollmentScope reads the state LockClusterActive and LockTenantActive
// check, without locking it.
func (q *Queries) GetEdgeEnrollmentScope(ctx context.Context, clusterID, tenantID string) (EdgeEnrollmentScopeRow, error) {
	var out EdgeEnrollmentScopeRow
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1 AND is_active = TRUE),
		       EXISTS (SELECT 1 FROM quartermaster.tenants WHERE id = NULLIF($2::text, '')::uuid AND is_active = TRUE)
	`, clusterID, tenantID).Scan(&out.ClusterActive, &out.TenantActive)
	return out, err
}

type EdgeEnrollmentNodeRow struct {
	ClusterID, Status string
}

// LockEdgeEnrollmentNode reads an existing node and holds its status until the
// transaction ends.
func (q *Queries) LockEdgeEnrollmentNode(ctx context.Context, nodeID string) (EdgeEnrollmentNodeRow, error) {
	var out EdgeEnrollmentNodeRow
	err := q.db.QueryRowContext(ctx, `
		SELECT cluster_id, COALESCE(status, '')
		FROM quartermaster.infrastructure_nodes
		WHERE node_id = $1
		FOR SHARE
	`, nodeID).Scan(&out.ClusterID, &out.Status)
	return out, err
}

// TerminalNodeHasIdentity reports whether an evicted or retired node is
// enrolled with this machine ID, MAC hash, or identity key.
func (q *Queries) TerminalNodeHasIdentity(ctx context.Context, machineIDSHA, macsSHA string, publicKey []byte) (bool, error) {
	var exists bool
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM quartermaster.node_fingerprints nf
			JOIN quartermaster.infrastructure_nodes n ON n.node_id = nf.node_id
			WHERE n.status IN ('retired', 'evicted')
			  AND (nf.fingerprint_machine_sha256 = NULLIF($1::text, '')
			       OR nf.fingerprint_macs_sha256 = NULLIF($2::text, '')
			       OR nf.node_identity_public_key_ed25519 = $3)
		)
	`, machineIDSHA, macsSHA, publicKey).Scan(&exists)
	return exists, err
}

type CreateEdgeNodeParams struct {
	ID, NodeID, ClusterID, Hostname string
	ExternalIP, Latitude, Longitude any
}

// CreateEdgeNode records a token-enrolled edge as active and runtime_enrolled.
// Such an edge never joins the WireGuard mesh, so no SyncMesh heartbeat will
// promote it out of the column default 'offline'; the owner's enrollment token
// is the admission act. Later operator transitions (drain, remove, evict) still
// win because reconnects never touch status.
func (q *Queries) CreateEdgeNode(ctx context.Context, arg CreateEdgeNodeParams) error {
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_nodes (id, node_id, cluster_id, node_name, node_type, external_ip, latitude, longitude, tags, metadata, status, enrollment_origin, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'edge', $5::inet, $6, $7, '{}', '{}', 'active', 'runtime_enrolled', NOW(), NOW())
	`, arg.ID, arg.NodeID, arg.ClusterID, arg.Hostname, arg.ExternalIP, arg.Latitude, arg.Longitude)
	return err
}

func (q *Queries) IncrementBootstrapTokenUsage(ctx context.Context, tokenID string) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.bootstrap_tokens SET usage_count = usage_count + 1, used_at = NOW() WHERE id = $1
	`, tokenID)
	return err
}

type UpsertEdgeNodeFingerprintParams struct {
	TenantID, NodeID, MachineIDSHA, MACsSHA, AttrsJSON string
	IPs                                                []string
	PublicKeyEd25519                                   []byte
}

func (q *Queries) UpsertEdgeNodeFingerprint(ctx context.Context, arg UpsertEdgeNodeFingerprintParams) error {
	result, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.node_fingerprints (
			tenant_id, node_id, fingerprint_machine_sha256, fingerprint_macs_sha256,
			node_identity_public_key_ed25519, seen_ips, attrs
		)
		VALUES ($1, $2, NULLIF($3,''), NULLIF($4,''), $5, $6::inet[], $7)
		ON CONFLICT (node_id) DO UPDATE SET
			attrs = CASE WHEN EXCLUDED.attrs IS NULL OR EXCLUDED.attrs = '{}'::jsonb THEN quartermaster.node_fingerprints.attrs ELSE EXCLUDED.attrs END,
			last_seen = NOW(), seen_ips = quartermaster.node_fingerprints.seen_ips || EXCLUDED.seen_ips
		WHERE quartermaster.node_fingerprints.tenant_id = EXCLUDED.tenant_id
		  AND quartermaster.node_fingerprints.node_identity_public_key_ed25519 = EXCLUDED.node_identity_public_key_ed25519
		  AND (EXCLUDED.fingerprint_machine_sha256 IS NULL OR quartermaster.node_fingerprints.fingerprint_machine_sha256 = EXCLUDED.fingerprint_machine_sha256)
		  AND (EXCLUDED.fingerprint_macs_sha256 IS NULL OR quartermaster.node_fingerprints.fingerprint_macs_sha256 = EXCLUDED.fingerprint_macs_sha256)
	`, arg.TenantID, arg.NodeID, arg.MachineIDSHA, arg.MACsSHA, arg.PublicKeyEd25519, pq.Array(arg.IPs), arg.AttrsJSON)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("node fingerprint binding conflicts with existing owner, key, or stable fingerprint")
	}
	return nil
}

type EdgeNodeFingerprintBinding struct {
	TenantID, MachineIDSHA, MACsSHA string
	PublicKeyEd25519                []byte
}

func (q *Queries) GetEdgeNodeFingerprintBindingForUpdate(ctx context.Context, nodeID string) (EdgeNodeFingerprintBinding, error) {
	var out EdgeNodeFingerprintBinding
	err := q.db.QueryRowContext(ctx, `
		SELECT tenant_id::text, COALESCE(fingerprint_machine_sha256, ''),
		       COALESCE(fingerprint_macs_sha256, ''), node_identity_public_key_ed25519
		FROM quartermaster.node_fingerprints
		WHERE node_id = $1
		FOR UPDATE
	`, nodeID).Scan(&out.TenantID, &out.MachineIDSHA, &out.MACsSHA, &out.PublicKeyEd25519)
	return out, err
}

// ErrNodeIdentityRotationFenced refuses a key rotation whose node no longer has
// the tenant and stable fingerprint the caller proved.
var ErrNodeIdentityRotationFenced = errors.New("node identity rotation lost its ownership or stable-fingerprint fence")

func (q *Queries) RotateEdgeNodeIdentityKey(ctx context.Context, tenantID, nodeID, machineIDSHA, macsSHA string, publicKey []byte) error {
	result, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.node_fingerprints
		SET node_identity_public_key_ed25519 = $5, last_seen = NOW()
		WHERE tenant_id = $1::uuid AND node_id = $2
		  AND ($3 = '' OR fingerprint_machine_sha256 = $3)
		  AND ($4 = '' OR fingerprint_macs_sha256 = $4)
	`, tenantID, nodeID, machineIDSHA, macsSHA, publicKey)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrNodeIdentityRotationFenced
	}
	return nil
}

type ExistingInfrastructureNodeRow struct {
	ClusterID     string
	WireguardIP   sql.NullString
	WireguardPort sql.NullInt32
	Status        string
}

// GetExistingInfrastructureNode reads an existing node and holds its status
// until the transaction ends.
func (q *Queries) GetExistingInfrastructureNode(ctx context.Context, nodeID string) (ExistingInfrastructureNodeRow, error) {
	var out ExistingInfrastructureNodeRow
	err := q.db.QueryRowContext(ctx, `
		SELECT cluster_id, host(wireguard_ip), wireguard_listen_port, COALESCE(status, '')
		FROM quartermaster.infrastructure_nodes WHERE node_id = $1
		FOR SHARE
	`, nodeID).Scan(&out.ClusterID, &out.WireguardIP, &out.WireguardPort, &out.Status)
	return out, err
}

// TerminalNodeHasMeshKey reports whether an evicted or retired node is enrolled
// with this WireGuard public key.
func (q *Queries) TerminalNodeHasMeshKey(ctx context.Context, publicKey string) (bool, error) {
	var exists bool
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM quartermaster.infrastructure_nodes
			WHERE wireguard_public_key = $1 AND status IN ('retired', 'evicted')
		)
	`, publicKey).Scan(&exists)
	return exists, err
}

func (q *Queries) MergeInfrastructureNodeMetadata(ctx context.Context, nodeID, metadata string) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.infrastructure_nodes
		SET metadata = COALESCE(metadata, '{}'::jsonb) || $2::jsonb, updated_at = NOW()
		WHERE node_id = $1
	`, nodeID, metadata)
	return err
}

type CreateInfrastructureNodeParams struct {
	ID, NodeID, ClusterID, Hostname, NodeType string
	ExternalIP, InternalIP                    any
	WireguardIP, WireguardPublicKey           string
	WireguardPort                             int32
	Latitude, Longitude                       any
	Metadata                                  string
}

func (q *Queries) CreateInfrastructureNode(ctx context.Context, arg CreateInfrastructureNodeParams) error {
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_nodes (id, node_id, cluster_id, node_name, node_type, external_ip, internal_ip, wireguard_ip, wireguard_public_key, wireguard_listen_port, enrollment_origin, latitude, longitude, tags, metadata, last_heartbeat, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6::inet, $7::inet, $8::inet, $9, $10, 'runtime_enrolled', $11, $12, '{}', $13::jsonb, NOW(), NOW(), NOW())
	`, arg.ID, arg.NodeID, arg.ClusterID, arg.Hostname, arg.NodeType, arg.ExternalIP, arg.InternalIP,
		arg.WireguardIP, arg.WireguardPublicKey, arg.WireguardPort, arg.Latitude, arg.Longitude, arg.Metadata)
	return err
}

func (q *Queries) GetNodeEnrollmentOrigin(ctx context.Context, nodeID string) (string, error) {
	var origin string
	err := q.db.QueryRowContext(ctx, `SELECT enrollment_origin FROM quartermaster.infrastructure_nodes WHERE node_id = $1`, nodeID).Scan(&origin)
	return origin, err
}
func (q *Queries) UpdateNodeEnrollmentOrigin(ctx context.Context, nodeID, origin string) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.infrastructure_nodes SET enrollment_origin = $1, updated_at = NOW() WHERE node_id = $2
	`, origin, nodeID)
	return err
}

type BootstrapReplayTokenRow struct {
	TenantID, ClusterID, ExpectedIP sql.NullString
	ExpiresAt                       time.Time
}

func (q *Queries) GetBootstrapReplayToken(ctx context.Context, tokenHash string) (BootstrapReplayTokenRow, error) {
	var out BootstrapReplayTokenRow
	err := q.db.QueryRowContext(ctx, `
		SELECT tenant_id::text, COALESCE(cluster_id, ''), expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens WHERE token_hash = $1 AND kind = 'infrastructure_node'
	`, tokenHash).Scan(&out.TenantID, &out.ClusterID, &out.ExpiresAt, &out.ExpectedIP)
	return out, err
}

type BootstrapReplayNodeRow struct {
	ClusterID, PublicKey, WireguardIP sql.NullString
	WireguardPort                     sql.NullInt32
	TenantID                          sql.NullString
	Status                            string
}

func (q *Queries) GetBootstrapReplayNode(ctx context.Context, nodeID string) (BootstrapReplayNodeRow, error) {
	var out BootstrapReplayNodeRow
	err := q.db.QueryRowContext(ctx, `
		SELECT n.cluster_id, n.wireguard_public_key, host(n.wireguard_ip), n.wireguard_listen_port, c.owner_tenant_id::text, COALESCE(n.status, '')
		FROM quartermaster.infrastructure_nodes n
		JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
		WHERE n.node_id = $1
		FOR SHARE OF n
	`, nodeID).Scan(&out.ClusterID, &out.PublicKey, &out.WireguardIP, &out.WireguardPort, &out.TenantID, &out.Status)
	return out, err
}
