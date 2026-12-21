package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	mistOwnerUser   = "acme-user"
	mistOwnerTenant = "tenant-acme"
	mistNode        = "edge-acme-1"
	mistCluster     = "acme-private"
)

var mistPrincipalColumns = []string{"role", "platform_operator", "account_active", "sessions_revoked_at", "credential_active"}

// mistPrincipal is what Commodore's database answers about the principal that
// minted a session.
type mistPrincipal struct {
	missing, inactive, suspended bool
	credentialEnded              bool
	operator                     bool
	role                         string
	revokedAt                    time.Time
	err                          error
}

func mistPrincipalServer(t *testing.T, minted *CommodoreServer, p mistPrincipal) *CommodoreServer {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	role := p.role
	if role == "" {
		role = "owner"
	}
	var revokedAt any
	if !p.revokedAt.IsZero() {
		revokedAt = p.revokedAt
	}
	rows := sqlmock.NewRows(mistPrincipalColumns)
	if !p.missing {
		rows.AddRow(role, p.operator, !p.inactive && !p.suspended, revokedAt, !p.credentialEnded)
	}
	query := mock.ExpectQuery("GetMistAdminPrincipal")
	if p.err != nil {
		query.WillReturnError(p.err)
	} else {
		query.WillReturnRows(rows)
	}
	return &CommodoreServer{db: db, logger: minted.logger, runtimeSettings: minted.runtimeSettings}
}

func mistNodeRecord(change func(*quartermasterpb.NodeOwnerResponse)) *quartermasterpb.NodeOwnerResponse {
	owner := tenantOwnedOwner(mistNode, mistCluster, mistOwnerTenant)
	if change != nil {
		change(owner)
	}
	return owner
}

func withNodeStatus(nodeStatus string) func(*quartermasterpb.NodeOwnerResponse) {
	return func(n *quartermasterpb.NodeOwnerResponse) { n.NodeStatus = nodeStatus }
}

func withClusterDisabled(n *quartermasterpb.NodeOwnerResponse) { n.ClusterIsActive = false }

func withOwner(tenantID string) func(*quartermasterpb.NodeOwnerResponse) {
	return func(n *quartermasterpb.NodeOwnerResponse) { n.OwnerTenantId = &tenantID }
}

func mintMistSession(t *testing.T, ctx context.Context, nodeID string) (*CommodoreServer, string) {
	t.Helper()
	srv := newMistAdminTestServer(t)
	stubOwnership(t, mistNodeRecord(nil), nil, clusterResp(mistCluster, false), nil)
	resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: nodeID})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return srv, resp.GetToken()
}

func validateMistSession(server *CommodoreServer, token, nodeID string) (*commodorepb.ValidateMistAdminSessionResponse, error) {
	return server.ValidateMistAdminSession(context.Background(), &commodorepb.ValidateMistAdminSessionRequest{Token: token, ExpectedNodeId: nodeID})
}

// A session is worth only what its principal and node are worth when it is
// used, whatever held when it was minted.
func TestValidateMistAdminSessionUsesCurrentAuthority(t *testing.T) {
	for _, tc := range []struct {
		name      string
		principal mistPrincipal
		node      func(*quartermasterpb.NodeOwnerResponse)
		nodeErr   error
		valid     bool
		code      codes.Code
	}{
		{name: "unchanged", valid: true},
		{name: "admin role", principal: mistPrincipal{role: "admin"}, valid: true},
		{name: "offline node", node: withNodeStatus(quartermasterpb.NodeStatusOffline), valid: true},
		{name: "revocation before the mint", principal: mistPrincipal{revokedAt: time.Now().Add(-time.Hour)}, valid: true},
		{name: "user demoted", principal: mistPrincipal{role: "member"}},
		{name: "user deactivated", principal: mistPrincipal{inactive: true}},
		{name: "user gone", principal: mistPrincipal{missing: true}},
		{name: "tenant suspended", principal: mistPrincipal{suspended: true}},
		{name: "every session revoked", principal: mistPrincipal{revokedAt: time.Now().Add(time.Second)}},
		{name: "credential ended", principal: mistPrincipal{credentialEnded: true}},
		{name: "principal unreadable", principal: mistPrincipal{err: errors.New("db down")}, code: codes.Unavailable},
		{name: "node owned by another tenant", node: withOwner("tenant-other")},
		{name: "node without owner", node: func(n *quartermasterpb.NodeOwnerResponse) { n.OwnerTenantId = nil }},
		{name: "node in another cluster", node: func(n *quartermasterpb.NodeOwnerResponse) { n.ClusterId = "acme-other" }},
		{name: "cluster disabled", node: withClusterDisabled},
		{name: "node evicted", node: withNodeStatus(quartermasterpb.NodeStatusEvicted)},
		{name: "node retired", node: withNodeStatus(quartermasterpb.NodeStatusRetired)},
		{name: "node gone", nodeErr: status.Error(codes.NotFound, "Node not found")},
		{name: "node unreadable", nodeErr: status.Error(codes.Unavailable, "quartermaster down"), code: codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, token := mintMistSession(t, ctxAs(mistOwnerUser, mistOwnerTenant, "owner"), mistNode)
			validator := mistPrincipalServer(t, minted, tc.principal)
			if tc.nodeErr != nil {
				stubOwnership(t, nil, tc.nodeErr, nil, nil)
			} else {
				stubOwnership(t, mistNodeRecord(tc.node), nil, nil, nil)
			}
			resp, err := validateMistSession(validator, token, mistNode)
			if status.Code(err) != tc.code || resp.GetValid() != tc.valid {
				t.Fatalf("validate = (valid %v, %v), want valid %v, code %v", resp.GetValid(), err, tc.valid, tc.code)
			}
			if tc.valid && tc.principal.role != "" && resp.GetRole() != tc.principal.role {
				t.Fatalf("role = %q, want the current %q", resp.GetRole(), tc.principal.role)
			}
		})
	}
}

// A replayed token is refused on every node but its own.
func TestValidateMistAdminSessionRefusesReplayOnAnotherNode(t *testing.T) {
	minted, token := mintMistSession(t, ctxAs(mistOwnerUser, mistOwnerTenant, "owner"), mistNode)
	resp, err := validateMistSession(mistPrincipalServer(t, minted, mistPrincipal{}), token, "edge-acme-2")
	if err != nil || resp.GetValid() {
		t.Fatalf("replay on another node = (%v, %v), want refused", resp.GetValid(), err)
	}
}

// The operator grant must hold at the mint and now. A session minted without it
// never gains it from its user.
func TestValidateMistAdminSessionOperatorGrant(t *testing.T) {
	operator := ctxAsOperator("staff", "tenant-ops", "member")
	granted := mistPrincipal{operator: true, role: "member"}
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		principal mistPrincipal
		node      func(*quartermasterpb.NodeOwnerResponse)
		valid     bool
	}{
		{"operator on a tenant node", operator, granted, nil, true},
		{"operator on a disabled cluster", operator, granted, withClusterDisabled, true},
		{"operator on an evicted node", operator, granted, withNodeStatus(quartermasterpb.NodeStatusEvicted), false},
		{"grant withdrawn", operator, mistPrincipal{role: "member"}, nil, false},
		{"session minted without the grant", ctxAs(mistOwnerUser, mistOwnerTenant, "owner"), mistPrincipal{operator: true}, withOwner("tenant-other"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, token := mintMistSession(t, tc.ctx, mistNode)
			validator := mistPrincipalServer(t, minted, tc.principal)
			stubOwnership(t, mistNodeRecord(tc.node), nil, nil, nil)
			resp, err := validateMistSession(validator, token, mistNode)
			if err != nil || resp.GetValid() != tc.valid {
				t.Fatalf("validate = (valid %v, %v), want valid %v", resp.GetValid(), err, tc.valid)
			}
		})
	}
}

func TestMintMistAdminSessionRefusesDisabledClusterAndTerminalNode(t *testing.T) {
	owner := ctxAs(mistOwnerUser, mistOwnerTenant, "owner")
	operator := ctxAsOperator("staff", "tenant-ops", "member")
	evicted := withNodeStatus(quartermasterpb.NodeStatusEvicted)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		node func(*quartermasterpb.NodeOwnerResponse)
		want codes.Code
	}{
		{"owner on a disabled cluster", owner, withClusterDisabled, codes.PermissionDenied},
		{"owner on an evicted node", owner, evicted, codes.PermissionDenied},
		{"operator on a disabled cluster", operator, withClusterDisabled, codes.OK},
		{"operator on an evicted node", operator, evicted, codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMistAdminTestServer(t)
			stubOwnership(t, mistNodeRecord(tc.node), nil, clusterResp(mistCluster, false), nil)
			_, err := srv.MintMistAdminSession(tc.ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: mistNode})
			if status.Code(err) != tc.want {
				t.Fatalf("mint = %v, want %v", err, tc.want)
			}
		})
	}
}

// A registry UUID names the same node as its logical ID, which is the ID that
// the node's own connection carries.
func TestMintMistAdminSessionBindsTheLogicalNodeID(t *testing.T) {
	minted, token := mintMistSession(t, ctxAs(mistOwnerUser, mistOwnerTenant, "owner"), "5b1f0e6e-6a86-4a42-9d3c-0d4b3f1f7a10")
	resp, err := validateMistSession(mistPrincipalServer(t, minted, mistPrincipal{}), token, mistNode)
	if err != nil || !resp.GetValid() {
		t.Fatalf("session minted by registry UUID = (%v, %v), want valid on the node", resp.GetValid(), err)
	}
}

// The credential that minted a session is recorded in it, so that revoking the
// credential ends the session.
func TestValidateMistAdminSessionFollowsItsCredential(t *testing.T) {
	owner := ctxAs(mistOwnerUser, mistOwnerTenant, "owner")
	apiToken := context.WithValue(owner, ctxkeys.KeyAuthType, "api_token")
	apiToken = context.WithValue(apiToken, ctxkeys.KeyPermissions, []string{"infrastructure:write"})
	wallet := context.WithValue(owner, ctxkeys.KeyAuthType, "wallet")
	for _, tc := range []struct {
		name                       string
		ctx                        context.Context
		sessionID, tokenID, wallet string
	}{
		{name: "login session", ctx: context.WithValue(owner, ctxkeys.KeySessionID, "session-1"), sessionID: "session-1"},
		{name: "API token", ctx: context.WithValue(apiToken, ctxkeys.KeyAPITokenID, "token-1"), tokenID: "token-1"},
		{name: "wallet", ctx: context.WithValue(wallet, ctxkeys.KeyWalletAddr, "0xabc"), wallet: "0xabc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, token := mintMistSession(t, tc.ctx, mistNode)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("GetMistAdminPrincipal").
				WithArgs(tc.sessionID, tc.tokenID, tc.wallet, mistOwnerUser, mistOwnerTenant).
				WillReturnRows(sqlmock.NewRows(mistPrincipalColumns).AddRow("owner", false, true, nil, false))
			validator := &CommodoreServer{db: db, logger: minted.logger, runtimeSettings: minted.runtimeSettings}
			resp, err := validateMistSession(validator, token, mistNode)
			if err != nil || resp.GetValid() {
				t.Fatalf("session of an ended credential = (%v, %v), want refused", resp.GetValid(), err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("API token without an ID", func(t *testing.T) {
		stubOwnership(t, mistNodeRecord(nil), nil, clusterResp(mistCluster, false), nil)
		_, err := newMistAdminTestServer(t).MintMistAdminSession(apiToken, &commodorepb.MintMistAdminSessionRequest{NodeId: mistNode})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("mint = %v, want PermissionDenied", err)
		}
	})
}
