//go:build schema_verify

package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const suspensionPassword = "suspension-test-password"

// suspensionFixture is a tenant with an email owner and a wallet-only user
// whose email is NULL, plus a push stream, a pull stream and one credential of
// every kind.
type suspensionFixture struct {
	t                                *testing.T
	db                               *sql.DB
	server                           *CommodoreServer
	cfg                              CommodoreServerConfig
	tenant, owner, walletUser        string
	email, walletKey, wallet         string
	pushID, pullID, pushName         string
	pushKey, pushPlayback, pullName  string
	apiToken, accessToken, walletJWT string
	refreshToken                     string
	nonce                            int
}

func (f *suspensionFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func newSuspensionFixture(t *testing.T, db *sql.DB, walletKey string) *suspensionFixture {
	t.Helper()
	id := uuid.NewString()
	f := &suspensionFixture{t: t, db: db, tenant: uuid.NewString(), owner: uuid.NewString(), walletUser: uuid.NewString(),
		email: id + "@suspension.test", walletKey: walletKey, pushID: uuid.NewString(), pullID: uuid.NewString(),
		pushName: "push-" + id, pushKey: "key-" + id, pushPlayback: "play-" + id, pullName: "pull-" + id, apiToken: "fw_" + id}
	settings := refreshTokenTestSettings()
	settings.Branding = config.EmailBranding{WebAppURL: "https://console.example.test"}
	pullKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "pull-source-uri")
	if err != nil {
		t.Fatal(err)
	}
	logger := logrus.New()
	f.server = &CommodoreServer{db: db, logger: logger, tokenHasher: testTokenHasher(t), pullSourceEncryptor: pullKeys,
		runtimeSettings: func() RuntimeSettings { return settings }, purserClient: startPurserEntitlementFake(t, &purserEntitlementFake{})}
	f.cfg = CommodoreServerConfig{DB: db, Logger: logger, JWTSecret: settings.JWTSecret, ServiceToken: "suspension-service-token"}

	address, _, err := auth.SignWalletMessage(walletKey, "address")
	if err != nil {
		t.Fatal(err)
	}
	if f.wallet, err = auth.NormalizeEthAddress(address); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword(suspensionPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO commodore.users(id,tenant_id,email,password_hash,role,is_active,verified) VALUES($1,$2,$3,$4,'owner',true,true)`, f.owner, f.tenant, f.email, hash)
	f.exec(`INSERT INTO commodore.users(id,tenant_id,email,password_hash,role,is_active,verified) VALUES($1,$2,NULL,'','owner',true,true)`, f.walletUser, f.tenant)
	f.exec(`INSERT INTO commodore.wallet_identities(user_id,tenant_id,wallet_address,chain_type) VALUES($1,$2,$3,'ethereum')`, f.walletUser, f.tenant, f.wallet)
	f.exec(`INSERT INTO commodore.api_tokens(tenant_id,user_id,token_value,token_name,permissions,is_active) VALUES($1,$2,$3,'automation',ARRAY['streams:write'],true)`, f.tenant, f.owner, hashToken(f.apiToken))
	f.exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,internal_name,stream_key,playback_id,title) VALUES($1,$2,$3,$4,$5,$6,'Push')`, f.pushID, f.tenant, f.owner, f.pushName, f.pushKey, f.pushPlayback)
	f.exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,internal_name,stream_key,playback_id,title,ingest_mode) VALUES($1::text::uuid,$2,$3,$4,$1::text,$1::text,'Pull','pull')`, f.pullID, f.tenant, f.owner, f.pullName)
	source, err := pullKeys.Encrypt("https://source.example.test/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO commodore.stream_pull_sources(stream_id,source_uri_enc,enabled) VALUES($1,$2,true)`, f.pullID, source)
	if err = f.server.withEventTx(t.Context(), func(tx *sql.Tx) error {
		response, issueErr := f.server.issueUserSessionTx(t.Context(), tx, f.owner, f.tenant, SessionContext{AuthMethod: "password", ClientID: "web", DeviceLabel: "browser", passwordHash: hash})
		if issueErr == nil {
			f.accessToken, f.refreshToken = response.GetToken(), response.GetRefreshToken()
		}
		return issueErr
	}); err != nil {
		t.Fatal(err)
	}
	if f.walletJWT, err = auth.GenerateWalletBearerJWT(f.walletUser, f.tenant, "", "owner", f.wallet, settings.JWTSecret); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *suspensionFixture) service() context.Context {
	return context.WithValue(f.t.Context(), ctxkeys.KeyAuthType, "service")
}

// setSuspended writes the state directly, so a refusal below can only come
// from reading it. It clears the server's suspension cache the way
// AdminSuspendTenant and AdminUnsuspendTenant do after writing it.
func (f *suspensionFixture) setSuspended(suspended bool) {
	f.t.Helper()
	f.exec(`INSERT INTO commodore.tenant_account_states(tenant_id) VALUES($1) ON CONFLICT (tenant_id) DO NOTHING`, f.tenant)
	f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=CASE WHEN $2::boolean THEN NOW() END WHERE tenant_id=$1`, f.tenant, suspended)
	f.server.tenantSuspensions.invalidate(f.tenant)
}

// walletProof is a signed, stored, single-use sign-in challenge.
func (f *suspensionFixture) walletProof() *commodorepb.WalletLoginRequest {
	f.t.Helper()
	f.nonce++
	message := fmt.Sprintf("Sign in to FrameWorks. Nonce: %s-%d", f.tenant, f.nonce)
	address, signature, err := auth.SignWalletMessage(f.walletKey, message)
	if err != nil {
		f.t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(message))
	f.exec(`INSERT INTO commodore.wallet_auth_challenges(wallet_address,chain_id,message_hash,expires_at) VALUES($1,1,$2,NOW()+INTERVAL '10 minutes')`, f.wallet, digest[:])
	return &commodorepb.WalletLoginRequest{WalletAddress: address, Message: message, Signature: signature}
}

// call runs handler behind the interceptors a production unary call passes.
func (f *suspensionFixture) call(token, method string, handler grpc.UnaryHandler) error {
	ctx := metadata.NewIncomingContext(f.t.Context(), metadata.Pairs("authorization", "Bearer "+token))
	next := handler
	interceptors := commodoreAccessInterceptors(f.cfg, f.server)
	for i := len(interceptors) - 1; i >= 0; i-- {
		interceptor, inner := interceptors[i], next
		next = func(ctx context.Context, req any) (any, error) {
			return interceptor(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, inner)
		}
	}
	_, err := next(ctx, nil)
	return err
}

func (f *suspensionFixture) delegatedAPIToken() string {
	f.t.Helper()
	token, err := auth.GenerateDelegatedAPITokenJWT(f.owner, f.tenant, f.email, "owner", "30000000-0000-4000-8000-0000000000e2", []string{"streams:write"}, "commodore", f.cfg.JWTSecret)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f *suspensionFixture) delegatedWallet() string {
	f.t.Helper()
	token, err := auth.GenerateDelegatedWalletJWT(f.walletUser, f.tenant, "", "owner", f.wallet, "commodore", time.Now().Add(time.Minute), f.cfg.JWTSecret)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

func refusedWith(err error, want ...codes.Code) bool {
	for _, code := range want {
		if status.Code(err) == code {
			return true
		}
	}
	return false
}

func TestTenantSuspensionRefusesAccess_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, "4c0883a69102937d6231471b5dbb6204fe51296170827922b7a56c91b8b56d09")
	bystander := newSuspensionFixture(t, db, "8f2a55949038a9610f50fb23b5883af3b4ecb3c3bb792cbcefbd1542c692be63")
	ctx := t.Context()

	// Each probe returns nil when access is granted, errRefused when the
	// expected refusal is returned, and any other error when neither holds.
	errRefused := errors.New("refused")
	type probe struct {
		name string
		run  func(f *suspensionFixture) error
	}
	probes := []probe{
		{"email sign-in", func(f *suspensionFixture) error {
			_, err := f.server.Login(ctx, &commodorepb.LoginRequest{Email: f.email, Password: suspensionPassword, HumanCheck: "human", Behavior: goodBehavior()})
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			return err
		}},
		{"session issuance", func(f *suspensionFixture) error {
			// PKCE and device-code redemption issue through this path.
			err := f.server.withEventTx(ctx, func(tx *sql.Tx) error {
				_, issueErr := f.server.issueUserSessionTx(ctx, tx, f.owner, f.tenant, SessionContext{AuthMethod: "device_code", ClientID: "cli", DeviceLabel: "terminal"})
				return issueErr
			})
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			return err
		}},
		{"wallet sign-in with a NULL email", func(f *suspensionFixture) error {
			_, err := f.server.WalletLogin(ctx, f.walletProof())
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			return err
		}},
		{"wallet headers and agent access", func(f *suspensionFixture) error {
			_, err := f.server.VerifyWalletAuth(f.service(), f.walletProof())
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			return err
		}},
		{"wallet identity lookup", func(f *suspensionFixture) error {
			response, err := f.server.GetOrCreateWalletUser(f.service(), &commodorepb.GetOrCreateWalletUserRequest{ChainType: "ethereum", WalletAddress: f.wallet})
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			if err == nil && response.GetTenantId() != f.tenant {
				return fmt.Errorf("wallet resolved to tenant %s", response.GetTenantId())
			}
			return err
		}},
		{"refresh token", func(f *suspensionFixture) error {
			response, err := f.server.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: f.refreshToken})
			if refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			if err == nil {
				f.refreshToken = response.GetRefreshToken()
			}
			return err
		}},
		{"interactive session", func(f *suspensionFixture) error {
			response, err := f.server.ValidateSession(f.service(), &commodorepb.ValidateSessionRequest{Token: f.accessToken})
			if err == nil && !response.GetValid() && response.GetAccountDeactivated() {
				return errRefused
			}
			if err == nil && !response.GetValid() {
				return fmt.Errorf("session response=%v", response)
			}
			return err
		}},
		{"wallet bearer", func(f *suspensionFixture) error {
			response, err := f.server.ValidateSession(f.service(), &commodorepb.ValidateSessionRequest{Token: f.walletJWT})
			if err == nil && !response.GetValid() && response.GetAccountDeactivated() {
				return errRefused
			}
			if err == nil && !response.GetValid() {
				return fmt.Errorf("wallet bearer response=%v", response)
			}
			return err
		}},
		{"API token", func(f *suspensionFixture) error {
			response, err := f.server.ValidateAPIToken(f.service(), &commodorepb.ValidateAPITokenRequest{Token: f.apiToken})
			if err == nil && !response.GetValid() && response.GetAccountDeactivated() {
				return errRefused
			}
			if err == nil && !response.GetValid() {
				return fmt.Errorf("API token response=%v", response)
			}
			return err
		}},
		{"stream creation with an API token", func(f *suspensionFixture) error {
			err := f.call(f.delegatedAPIToken(), commodorepb.StreamService_CreateStream_FullMethodName, func(ctx context.Context, _ any) (any, error) {
				return f.server.CreateStream(ctx, &commodorepb.CreateStreamRequest{Title: "created"})
			})
			if refusedWith(err, codes.PermissionDenied) {
				return errRefused
			}
			return err
		}},
		{"stream edit with a wallet", func(f *suspensionFixture) error {
			reached := false
			err := f.call(f.delegatedWallet(), commodorepb.StreamService_UpdateStream_FullMethodName, func(context.Context, any) (any, error) {
				reached = true
				return nil, nil
			})
			if !reached && refusedWith(err, codes.PermissionDenied) {
				return errRefused
			}
			return err
		}},
		{"stream key rotation with a session", func(f *suspensionFixture) error {
			reached := false
			err := f.call(f.accessToken, commodorepb.StreamService_RefreshStreamKey_FullMethodName, func(context.Context, any) (any, error) {
				reached = true
				return nil, nil
			})
			if !reached && refusedWith(err, codes.Unauthenticated) {
				return errRefused
			}
			return err
		}},
		{"Mist admin session", func(f *suspensionFixture) error {
			stubOwnership(f.t, tenantOwnedOwner("edge-1", "cluster-1", f.tenant), nil, nil, nil)
			token, _, err := auth.GenerateMistAdminSessionJWT(auth.MistAdminSessionGrant{UserID: f.owner, TenantID: f.tenant, Role: "owner", NodeID: "edge-1", ClusterID: "cluster-1"}, 0, f.cfg.JWTSecret)
			if err != nil {
				return err
			}
			response, err := f.server.ValidateMistAdminSession(f.service(), &commodorepb.ValidateMistAdminSessionRequest{Token: token, ExpectedNodeId: "edge-1"})
			if err == nil && !response.GetValid() {
				return errRefused
			}
			return err
		}},
		{"stream key", func(f *suspensionFixture) error {
			response, err := f.server.ValidateStreamKey(f.service(), &commodorepb.ValidateStreamKeyRequest{StreamKey: f.pushKey})
			if err == nil && response.GetRejectionReason() == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED {
				return errRefused
			}
			if err == nil && !response.GetValid() {
				return fmt.Errorf("stream key response=%v", response)
			}
			return err
		}},
		{"stream context by key", func(f *suspensionFixture) error {
			response, err := f.server.ResolveStreamContext(f.service(), &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: f.pushKey}})
			if err == nil && response.GetRejectionReason() == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED {
				return errRefused
			}
			if err != nil && refusedWith(err, codes.Unavailable) {
				// An active tenant passes the account check and stops at routing,
				// which this fixture does not provide.
				return nil
			}
			return err
		}},
		{"stream context by playback ID", func(f *suspensionFixture) error {
			response, err := f.server.ResolveStreamContext(f.service(), &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_PlaybackId{PlaybackId: f.pushPlayback}})
			if err == nil && !response.GetAdmitted() {
				if response.GetTenantId() != f.tenant {
					return errors.New("refusal dropped the tenant that ending sessions are attributed to")
				}
				return errRefused
			}
			return err
		}},
		{"connected pull source", func(f *suspensionFixture) error {
			response, err := f.server.ResolvePullSourceByInternalName(f.service(), &commodorepb.ResolvePullSourceByInternalNameRequest{InternalName: f.pullName})
			if err == nil && !response.GetEnabled() && response.GetSourceUri() == "" {
				return errRefused
			}
			if err == nil && response.GetSourceUri() == "" {
				return fmt.Errorf("pull source response=%v", response)
			}
			return err
		}},
		{"publisher lease", func(f *suspensionFixture) error {
			_, err := commodoredb.New(f.db).AcquirePublisherLease(ctx, commodoredb.AcquirePublisherLeaseParams{TenantID: f.tenant, StreamID: f.pushID, InternalName: f.pushName,
				NodeID: sql.NullString{String: "node", Valid: true}, ControlCellID: sql.NullString{String: "cell", Valid: true}, ClusterID: sql.NullString{String: "cluster", Valid: true},
				ExecutionToken: sql.NullString{String: "execution", Valid: true}, LeaseSeconds: 30})
			if errors.Is(err, sql.ErrNoRows) {
				return errRefused
			}
			return err
		}},
	}
	check := func(stage string, f *suspensionFixture, want error) {
		t.Helper()
		for _, p := range probes {
			if got := p.run(f); !errors.Is(got, want) {
				t.Errorf("%s: %s = %v, want %v", stage, p.name, got, want)
			}
		}
	}

	check("before suspension", f, nil)
	tenants := countRows(t, db, `SELECT COUNT(DISTINCT tenant_id) FROM commodore.users`)
	f.setSuspended(true)
	check("while suspended", f, errRefused)
	check("another tenant while suspended", bystander, nil)
	if got := countRows(t, db, `SELECT COUNT(DISTINCT tenant_id) FROM commodore.users`); got != tenants {
		t.Errorf("a suspended wallet's sign-in changed the number of tenants from %d to %d", tenants, got)
	}
	var revocationDeactivated bool
	f.exec(`UPDATE commodore.users SET sessions_revoked_at=NOW() WHERE tenant_id=$1 AND id=$2`, f.tenant, f.walletUser)
	revocations, err := f.server.ListRecentSessionRevocations(f.service(), &commodorepb.ListRecentSessionRevocationsRequest{Since: timestamppb.New(time.Now().Add(-time.Minute))})
	if err != nil {
		t.Fatal(err)
	}
	for _, revocation := range revocations.GetRevocations() {
		if revocation.GetUserId() == f.walletUser && revocation.GetSessionId() == "" {
			revocationDeactivated = revocation.GetAccountDeactivated()
		}
	}
	if !revocationDeactivated {
		t.Error("a replica catching up on revocations keeps the suspended tenant's API-token connections open")
	}
	// Lifting the state alone restores every path but the revoked session of
	// the user above.
	f.setSuspended(false)
	f.exec(`UPDATE commodore.users SET sessions_revoked_at=NULL WHERE tenant_id=$1`, f.tenant)
	check("after the suspension", f, nil)
}
