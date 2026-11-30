//go:build schema_verify

package grpc

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestEdgeEnrollmentAuthority_RealPG(t *testing.T) {
	verifyEdgeEnrollmentAuthority(t, openQuartermasterRealPG(t, "fw-edge-enrollment-authority"))
}

func TestEdgeEnrollmentAuthority_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_edge_enrollment_authority", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyEdgeEnrollmentAuthority(t, db)
}

// edgeEnrollmentFixture gives every case its own tenant, owned cluster, and
// token, so no case depends on state another one left behind.
type edgeEnrollmentFixture struct {
	db     *sql.DB
	server *QuartermasterServer
	seq    int
}

type edgeEnrollmentScope struct {
	tenant, cluster, token string
}

func (f *edgeEnrollmentFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *edgeEnrollmentFixture) scope(t *testing.T) edgeEnrollmentScope {
	t.Helper()
	f.seq++
	scope := edgeEnrollmentScope{
		tenant:  fmt.Sprintf("22222222-2222-4222-8222-%012d", f.seq),
		cluster: fmt.Sprintf("enrollment-%d", f.seq),
		token:   fmt.Sprintf("enrollment-token-%d", f.seq),
	}
	f.exec(t, `INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid, 'Enrollment tenant')`, scope.tenant)
	f.exec(t, `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id)
		VALUES ($1, $1, 'edge', 'enrollment.example', $2::uuid)`, scope.cluster, scope.tenant)
	f.exec(t, `INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_level, subscription_status, is_active)
		VALUES ($1::uuid, $2, 'owner', 'active', true)`, scope.tenant, scope.cluster)
	f.token(t, scope.token, scope.tenant, &scope.cluster)
	return scope
}

func (f *edgeEnrollmentFixture) token(t *testing.T, value, tenant string, cluster *string) {
	t.Helper()
	f.exec(t, `INSERT INTO quartermaster.bootstrap_tokens (token_hash, kind, tenant_id, cluster_id, usage_limit, expires_at)
		VALUES ($1, 'edge_node', $2::uuid, $3, 10, $4)`, hashBootstrapToken(value), tenant, cluster, time.Now().Add(24*time.Hour))
}

func (f *edgeEnrollmentFixture) enrollRequest(scope edgeEnrollmentScope, node string) *quartermasterpb.BootstrapEdgeNodeRequest {
	return &quartermasterpb.BootstrapEdgeNodeRequest{
		Token: scope.token, Hostname: node,
		Ips:                          []string{"203.0.113.10"},
		MachineIdSha256:              ptr("machine-" + node),
		MacsSha256:                   ptr("macs-" + node),
		NodeIdentityPublicKeyEd25519: enrollmentTestKey(node),
	}
}

func (f *edgeEnrollmentFixture) enroll(t *testing.T, scope edgeEnrollmentScope, node string) {
	t.Helper()
	if _, err := f.server.BootstrapEdgeNode(context.Background(), f.enrollRequest(scope, node)); err != nil {
		t.Fatalf("enroll %s: %v", node, err)
	}
}

func (f *edgeEnrollmentFixture) nodeExists(t *testing.T, node string) bool {
	t.Helper()
	var exists bool
	if err := f.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM quartermaster.infrastructure_nodes WHERE node_id = $1)`, node).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func enrollmentTestKey(node string) []byte {
	key := bytes.Repeat([]byte{0x11}, 32)
	copy(key, node)
	return key
}

// commitDuring starts change in an open transaction, runs call while it is
// uncommitted, then commits it and returns call's result. A call that returns
// before the commit is reported through early.
func (f *edgeEnrollmentFixture) commitDuring(t *testing.T, change string, args []any, call func() error) (result error, early bool) {
	t.Helper()
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err = tx.Exec(change, args...); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case result = <-done:
		early = true
	case <-time.After(time.Second):
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !early {
		result = <-done
	}
	return result, early
}

func verifyEdgeEnrollmentAuthority(t *testing.T, db *sql.DB) {
	t.Helper()
	server := NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)
	server.SetEventTokenHasher(testEventTokenHasher(t))
	f := &edgeEnrollmentFixture{db: db, server: server}
	ctx := context.Background()

	for _, terminal := range []string{"evicted", "retired"} {
		t.Run(terminal+" node is refused by every durable identifier", func(t *testing.T) {
			scope := f.scope(t)
			node, other := "node-"+scope.cluster, "other-"+scope.cluster
			f.enroll(t, scope, node)
			f.enroll(t, scope, other)
			f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, terminal)

			// The MAC and address in the machine-ID case belong to an active node.
			peerIP := fmt.Sprintf("198.51.100.%d", f.seq)
			f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet] WHERE node_id = $1`, node, peerIP)
			for name, req := range map[string]*quartermasterpb.ResolveNodeFingerprintRequest{
				"machine ID": {PeerIp: "203.0.113.10", MachineIdSha256: ptr("machine-" + node), MacsSha256: ptr("macs-" + other)},
				"MAC":        {PeerIp: "203.0.113.10", MacsSha256: ptr("macs-" + node)},
			} {
				if _, err := server.ResolveNodeFingerprint(serviceCtx(), req); status.Code(err) != codes.PermissionDenied {
					t.Errorf("%s lookup of %s node: %v, want PermissionDenied", name, terminal, err)
				}
			}
			// An address identifies no particular node, so a terminal node's
			// address is not a match.
			if _, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{PeerIp: peerIP}); status.Code(err) != codes.NotFound {
				t.Errorf("seen IP lookup of %s node: %v, want NotFound", terminal, err)
			}

			if _, err := server.BootstrapEdgeNode(ctx, f.enrollRequest(scope, node)); status.Code(err) != codes.PermissionDenied {
				t.Errorf("token enrollment of %s node: %v, want PermissionDenied", terminal, err)
			}
			rotate := f.enrollRequest(scope, node)
			rotate.NodeIdentityPublicKeyEd25519 = enrollmentTestKey("rotated-" + node)
			rotate.RotateNodeIdentity = true
			if _, err := server.BootstrapEdgeNode(ctx, rotate); status.Code(err) != codes.PermissionDenied {
				t.Errorf("identity rotation of %s node: %v, want PermissionDenied", terminal, err)
			}

			// Each case presents one identifier of the terminal node under a new node ID.
			for index, change := range []func(*quartermasterpb.BootstrapEdgeNodeRequest){
				func(r *quartermasterpb.BootstrapEdgeNodeRequest) { r.MachineIdSha256 = ptr("machine-" + node) },
				func(r *quartermasterpb.BootstrapEdgeNodeRequest) { r.MacsSha256 = ptr("macs-" + node) },
				func(r *quartermasterpb.BootstrapEdgeNodeRequest) {
					r.NodeIdentityPublicKeyEd25519 = enrollmentTestKey(node)
				},
			} {
				renamed := fmt.Sprintf("new%d-%s", index, scope.cluster)
				req := f.enrollRequest(scope, renamed)
				change(req)
				if _, err := server.BootstrapEdgeNode(ctx, req); status.Code(err) != codes.PermissionDenied {
					t.Errorf("enrollment case %d under a new node ID: %v, want PermissionDenied", index, err)
				}
				if f.nodeExists(t, renamed) {
					t.Errorf("enrollment case %d created node %s", index, renamed)
				}
			}
		})
	}

	// fingerprintRequest presents the same identifiers as an enrollment request,
	// from peerIP.
	fingerprintRequest := func(req *quartermasterpb.BootstrapEdgeNodeRequest, peerIP string) *quartermasterpb.ResolveNodeFingerprintRequest {
		return &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp: peerIP, MachineIdSha256: req.MachineIdSha256, MacsSha256: req.MacsSha256,
			NodeIdentityPublicKeyEd25519: req.GetNodeIdentityPublicKeyEd25519(),
		}
	}
	for _, terminal := range []string{"evicted", "retired"} {
		t.Run("new server enrolls at the address of a node that is "+terminal, func(t *testing.T) {
			scope := f.scope(t)
			node, replacement := "node-"+scope.cluster, "replacement-"+scope.cluster
			peerIP := fmt.Sprintf("198.51.100.%d", f.seq)
			f.enroll(t, scope, node)
			f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet] WHERE node_id = $1`, node, peerIP)
			f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, terminal)

			req := f.enrollRequest(scope, replacement)
			req.Ips = []string{peerIP}
			if _, err := server.ResolveNodeFingerprint(serviceCtx(), fingerprintRequest(req, peerIP)); status.Code(err) != codes.NotFound {
				t.Errorf("lookup of a new server: %v, want NotFound", err)
			}
			if _, err := server.BootstrapEdgeNode(ctx, req); err != nil {
				t.Fatalf("new server could not enroll: %v", err)
			}
			resp, err := server.ResolveNodeFingerprint(serviceCtx(), fingerprintRequest(req, peerIP))
			if err != nil || resp.GetCanonicalNodeId() != replacement {
				t.Errorf("lookup of the enrolled server = %v, %v, want %s", resp, err, replacement)
			}
		})

		t.Run("usable node shares an address with a later node that is "+terminal, func(t *testing.T) {
			scope := f.scope(t)
			usable, node := "usable-"+scope.cluster, "node-"+scope.cluster
			peerIP := fmt.Sprintf("198.51.100.%d", f.seq)
			f.enroll(t, scope, usable)
			f.enroll(t, scope, node)
			f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet], last_seen = NOW() - INTERVAL '1 hour' WHERE node_id = $1`, usable, peerIP)
			f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet], last_seen = NOW() WHERE node_id = $1`, node, peerIP)
			f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, terminal)

			resp, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
				PeerIp: peerIP, NodeIdentityPublicKeyEd25519: enrollmentTestKey(usable),
			})
			if err != nil || resp.GetCanonicalNodeId() != usable ||
				resp.GetMatchSource() != quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_PEER_IP {
				t.Errorf("seen IP lookup = %v, %v, want %s by address", resp, err, usable)
			}

			// Another server behind the address keeps the key-mismatch result,
			// whose exact text Foghorn uses to allow token enrollment.
			neighbor := f.enrollRequest(scope, "neighbor-"+scope.cluster)
			_, err = server.ResolveNodeFingerprint(serviceCtx(), fingerprintRequest(neighbor, peerIP))
			if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != "node identity key does not match enrolled fingerprint" {
				t.Errorf("lookup of another server at the address: %v, want the key-mismatch refusal", err)
			}
			if _, err := server.BootstrapEdgeNode(ctx, neighbor); err != nil {
				t.Errorf("another server at the address could not enroll: %v", err)
			}
		})
	}

	t.Run("evicted key with a new machine ID and MAC stays out of service", func(t *testing.T) {
		scope := f.scope(t)
		node, usable := "node-"+scope.cluster, "usable-"+scope.cluster
		peerIP := fmt.Sprintf("198.51.100.%d", f.seq)
		f.enroll(t, scope, node)
		f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet] WHERE node_id = $1`, node, peerIP)
		f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = 'evicted' WHERE node_id = $1`, node)

		refuse := func(stage string, lookup codes.Code) {
			t.Helper()
			renamed := "changed-" + scope.cluster
			for _, hostname := range []string{node, renamed} {
				req := f.enrollRequest(scope, hostname)
				req.Ips = []string{peerIP}
				req.MachineIdSha256, req.MacsSha256 = ptr("changed-machine-"+scope.cluster), ptr("changed-macs-"+scope.cluster)
				req.NodeIdentityPublicKeyEd25519 = enrollmentTestKey(node)
				if resp, err := server.ResolveNodeFingerprint(serviceCtx(), fingerprintRequest(req, peerIP)); status.Code(err) != lookup {
					t.Errorf("%s: lookup without a token = %v, %v, want %v", stage, resp, err, lookup)
				}
				if _, err := server.BootstrapEdgeNode(ctx, req); status.Code(err) != codes.PermissionDenied {
					t.Errorf("%s: token enrollment as %s: %v, want PermissionDenied", stage, hostname, err)
				}
			}
			if f.nodeExists(t, renamed) {
				t.Errorf("%s: node %s was created", stage, renamed)
			}
		}
		refuse("alone at the address", codes.NotFound)

		f.enroll(t, scope, usable)
		f.exec(t, `UPDATE quartermaster.node_fingerprints SET seen_ips = ARRAY[$2::inet], last_seen = NOW() - INTERVAL '1 hour' WHERE node_id = $1`, usable, peerIP)
		refuse("sharing the address with a usable node", codes.PermissionDenied)
	})

	for _, usable := range []string{"active", "offline", "maintenance"} {
		t.Run(usable+" node is accepted", func(t *testing.T) {
			scope := f.scope(t)
			node := "node-" + scope.cluster
			f.enroll(t, scope, node)
			f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, usable)
			resp, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
				PeerIp: "203.0.113.10", MachineIdSha256: ptr("machine-" + node),
			})
			if err != nil || resp.GetCanonicalNodeId() != node {
				t.Fatalf("resolve %s node: %v, %v", usable, resp, err)
			}
			f.enroll(t, scope, node)
		})
	}

	t.Run("only an operator or service returns a terminal node to service", func(t *testing.T) {
		scope := f.scope(t)
		node := "node-" + scope.cluster
		f.enroll(t, scope, node)
		owner := tenantCtx(scope.tenant, "owner")
		operator := context.WithValue(tenantCtx(scope.tenant, "member"), ctxkeys.KeyPlatformOperator, true)
		set := func(ctx context.Context, next string) error {
			_, err := server.UpdateNodeStatus(ctx, &quartermasterpb.UpdateNodeStatusRequest{NodeId: node, Status: next})
			return err
		}
		for _, terminal := range []string{"evicted", "retired"} {
			f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, terminal)
			for _, next := range []string{"active", "offline", "maintenance"} {
				if err := set(owner, next); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("owner moved %s node to %s: %v, want PermissionDenied", terminal, next, err)
				}
			}
			for name, caller := range map[string]context.Context{"operator": operator, "service": serviceCtx()} {
				f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = $2 WHERE node_id = $1`, node, terminal)
				if err := set(caller, "active"); err != nil {
					t.Fatalf("%s could not reactivate %s node: %v", name, terminal, err)
				}
			}
		}
		for _, next := range []string{"maintenance", "active", "retired"} {
			if err := set(owner, next); err != nil {
				t.Fatalf("owner could not set non-terminal node to %s: %v", next, err)
			}
		}
	})

	t.Run("owner cannot change nodes of a disabled cluster", func(t *testing.T) {
		scope := f.scope(t)
		node := "node-" + scope.cluster
		f.enroll(t, scope, node)
		f.exec(t, `UPDATE quartermaster.infrastructure_nodes SET status = 'offline' WHERE node_id = $1`, node)
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, scope.cluster)
		_, err := server.UpdateNodeStatus(tenantCtx(scope.tenant, "owner"), &quartermasterpb.UpdateNodeStatusRequest{NodeId: node, Status: "active"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("owner changed a node of a disabled cluster: %v, want NotFound", err)
		}
	})

	t.Run("disabled cluster or tenant refuses enrollment", func(t *testing.T) {
		for name, disable := range map[string]func(edgeEnrollmentScope){
			"cluster": func(s edgeEnrollmentScope) {
				f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, s.cluster)
			},
			"tenant": func(s edgeEnrollmentScope) {
				f.exec(t, `UPDATE quartermaster.tenants SET is_active = false WHERE id = $1::uuid`, s.tenant)
			},
		} {
			scope := f.scope(t)
			existing, added := "node-"+scope.cluster, "added-"+scope.cluster
			f.enroll(t, scope, existing)
			disable(scope)
			for _, node := range []string{existing, added} {
				if _, err := server.BootstrapEdgeNode(ctx, f.enrollRequest(scope, node)); status.Code(err) != codes.PermissionDenied {
					t.Errorf("disabled %s: enroll %s: %v, want PermissionDenied", name, node, err)
				}
			}
			if f.nodeExists(t, added) {
				t.Errorf("disabled %s: node %s was created", name, added)
			}
			resp, err := server.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: scope.token})
			if err != nil || resp.GetValid() {
				t.Errorf("disabled %s: token validation = %v, %v, want invalid", name, resp, err)
			}
		}
	})

	t.Run("machine ID of a node in a disabled cluster does not match another node", func(t *testing.T) {
		disabled, active := f.scope(t), f.scope(t)
		disabledNode, activeNode := "node-"+disabled.cluster, "node-"+active.cluster
		f.enroll(t, disabled, disabledNode)
		f.enroll(t, active, activeNode)
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, disabled.cluster)
		resp, err := server.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{
			PeerIp: "203.0.113.10", MachineIdSha256: ptr("machine-" + disabledNode), MacsSha256: ptr("macs-" + activeNode),
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("resolve = %v, %v, want PermissionDenied", resp, err)
		}
	})

	t.Run("edge token without a cluster is refused", func(t *testing.T) {
		scope := f.scope(t)
		unbound := scope
		unbound.token = "unbound-" + scope.token
		f.token(t, unbound.token, scope.tenant, nil)
		node := "unbound-" + scope.cluster
		if _, err := server.BootstrapEdgeNode(ctx, f.enrollRequest(unbound, node)); status.Code(err) != codes.InvalidArgument {
			t.Errorf("unbound token enrollment: %v, want InvalidArgument", err)
		}
		if f.nodeExists(t, node) {
			t.Error("unbound token created a node")
		}
		resp, err := server.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: unbound.token})
		if err != nil || resp.GetValid() {
			t.Errorf("unbound token validation = %v, %v, want invalid", resp, err)
		}
	})

	t.Run("enrollment waits for a concurrent disable or eviction", func(t *testing.T) {
		for _, test := range []struct {
			name, change string
			existing     bool
			arg          func(edgeEnrollmentScope, string) string
		}{
			{"cluster disable", `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, false,
				func(s edgeEnrollmentScope, _ string) string { return s.cluster }},
			{"tenant disable", `UPDATE quartermaster.tenants SET is_active = false WHERE id = $1::uuid`, false,
				func(s edgeEnrollmentScope, _ string) string { return s.tenant }},
			{"node eviction", `UPDATE quartermaster.infrastructure_nodes SET status = 'evicted' WHERE node_id = $1`, true,
				func(_ edgeEnrollmentScope, node string) string { return node }},
		} {
			scope := f.scope(t)
			node := "race-" + scope.cluster
			if test.existing {
				f.enroll(t, scope, node)
			}
			err, early := f.commitDuring(t, test.change, []any{test.arg(scope, node)}, func() error {
				_, callErr := server.BootstrapEdgeNode(ctx, f.enrollRequest(scope, node))
				return callErr
			})
			if early || status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s: enrollment returned %v (before commit: %v), want PermissionDenied after commit", test.name, err, early)
			}
			if !test.existing && f.nodeExists(t, node) {
				t.Errorf("%s: node was created", test.name)
			}
		}
	})

	t.Run("owner disables but does not re-enable a cluster or create its tokens", func(t *testing.T) {
		scope := f.scope(t)
		owner := consentActor(scope.tenant, "enrollment-owner", "owner")
		update := func(ctx context.Context, active bool) error {
			_, err := server.UpdateCluster(ctx, &quartermasterpb.UpdateClusterRequest{ClusterId: scope.cluster, IsActive: proto.Bool(active)})
			return err
		}
		createToken := func() error {
			_, err := server.CreateEnrollmentToken(owner, &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: scope.cluster})
			return err
		}
		if err := createToken(); err != nil {
			t.Fatalf("owner token for an active cluster: %v", err)
		}
		if err := update(owner, false); err != nil {
			t.Fatalf("owner could not disable its cluster: %v", err)
		}
		if err := createToken(); status.Code(err) != codes.PermissionDenied {
			t.Errorf("owner token for a disabled cluster: %v, want PermissionDenied", err)
		}
		if err := update(owner, true); status.Code(err) != codes.PermissionDenied {
			t.Errorf("owner re-enabled a disabled cluster: %v, want PermissionDenied", err)
		}
		if err := update(serviceCtx(), true); err != nil {
			t.Fatalf("service could not re-enable the cluster: %v", err)
		}

		var before, after int
		count := func() (n int) {
			t.Helper()
			if err := db.QueryRow(`SELECT COUNT(*) FROM quartermaster.bootstrap_tokens WHERE cluster_id = $1`, scope.cluster).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before = count()
		err, early := f.commitDuring(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, []any{scope.cluster}, createToken)
		after = count()
		if early || status.Code(err) != codes.PermissionDenied || after != before {
			t.Errorf("token creation during a disable returned %v (before commit: %v), tokens %d -> %d, want PermissionDenied after commit and no new token", err, early, before, after)
		}
	})
}
