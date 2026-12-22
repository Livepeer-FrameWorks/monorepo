//go:build schema_verify

package grpc

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	clusterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	mediapb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	suspensionWalletKeyA = "4c0883a69102937d6231471b5dbb6204fe51296170827922b7a56c91b8b56d09"
	suspensionWalletKeyB = "8f2a55949038a9610f50fb23b5883af3b4ecb3c3bb792cbcefbd1542c692be63"
)

func (f *suspensionFixture) operator() context.Context {
	return context.WithValue(ctxAsOperator("90000000-0000-4000-8000-0000000000aa", uuid.NewString(), "owner"), ctxkeys.KeyAuthType, "jwt")
}

func (f *suspensionFixture) text(query string, args ...any) string {
	f.t.Helper()
	var out sql.NullString
	if err := f.db.QueryRowContext(f.t.Context(), query, args...).Scan(&out); err != nil {
		f.t.Fatal(err)
	}
	return out.String
}

// preserved is everything a suspension must leave exactly as it was. It
// excludes the sign-in timestamps that a refused sign-in also records.
func (f *suspensionFixture) preserved() string {
	f.t.Helper()
	return f.text(`SELECT string_agg(id::text||':'||COALESCE(email,'NULL')||':'||is_active::text||':'||role, ',' ORDER BY id) FROM commodore.users WHERE tenant_id=$1`, f.tenant) + "|" +
		f.text(`SELECT string_agg(user_id::text||':'||chain_type||':'||wallet_address||':'||created_at::text, ',' ORDER BY wallet_address) FROM commodore.wallet_identities WHERE tenant_id=$1`, f.tenant) + "|" +
		f.text(`SELECT string_agg(to_jsonb(t)::text, ',' ORDER BY id) FROM commodore.api_tokens t WHERE tenant_id=$1`, f.tenant)
}

func (f *suspensionFixture) audits(action string) int {
	f.t.Helper()
	return countRows(f.t, f.db, `SELECT COUNT(*) FROM commodore.operator_account_audit WHERE tenant_id=$1 AND action=$2`, f.tenant, action)
}

func TestTenantSuspensionLifecycle_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	inactive := uuid.NewString()
	f.exec(`INSERT INTO commodore.users(id,tenant_id,email,role,is_active,verified) VALUES($1,$2,$3,'member',false,true)`, inactive, f.tenant, inactive+"@suspension.test")
	op := f.operator()
	suspend := func(ctx context.Context, tenant, reason string) (*commodorepb.AdminTenantSuspensionResponse, error) {
		return f.server.AdminSuspendTenant(ctx, &commodorepb.AdminSuspendTenantRequest{TenantId: tenant, Reason: reason})
	}
	unsuspend := func(ctx context.Context, tenant, reason string) (*commodorepb.AdminTenantSuspensionResponse, error) {
		return f.server.AdminUnsuspendTenant(ctx, &commodorepb.AdminUnsuspendTenantRequest{TenantId: tenant, Reason: reason})
	}

	t.Run("guards", func(t *testing.T) {
		for _, caller := range []context.Context{ctxAs(f.owner, f.tenant, "owner"), f.service(), context.WithValue(ctxAsOperator(f.owner, f.tenant, "owner"), ctxkeys.KeyAuthType, "api_token")} {
			if _, err := suspend(caller, f.tenant, "reason"); status.Code(err) != codes.PermissionDenied {
				t.Errorf("suspend without an operator JWT=%v", err)
			}
			if _, err := unsuspend(caller, f.tenant, "reason"); status.Code(err) != codes.PermissionDenied {
				t.Errorf("unsuspend without an operator JWT=%v", err)
			}
			if _, err := f.server.AdminListTenantUsers(caller, &commodorepb.AdminListTenantUsersRequest{TenantId: f.tenant}); status.Code(err) != codes.PermissionDenied {
				t.Errorf("user list without an operator JWT=%v", err)
			}
		}
		for _, reason := range []string{"", "  "} {
			if _, err := suspend(op, f.tenant, reason); status.Code(err) != codes.InvalidArgument {
				t.Errorf("suspend with reason %q=%v", reason, err)
			}
			if _, err := unsuspend(op, f.tenant, reason); status.Code(err) != codes.InvalidArgument {
				t.Errorf("unsuspend with reason %q=%v", reason, err)
			}
		}
		if _, err := suspend(op, "not-a-uuid", "reason"); status.Code(err) != codes.InvalidArgument {
			t.Errorf("malformed tenant=%v", err)
		}
		f.server.systemTenantID = uuid.MustParse(f.tenant)
		if _, err := suspend(op, f.tenant, "reason"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("system tenant=%v", err)
		}
		f.server.systemTenantID = uuid.Nil
		unknown := uuid.NewString()
		if _, err := suspend(op, unknown, "reason"); status.Code(err) != codes.NotFound {
			t.Errorf("unknown tenant=%v", err)
		}
		if got := countRows(t, db, `SELECT COUNT(*) FROM commodore.tenant_account_states WHERE tenant_id=$1`, unknown); got != 0 {
			t.Errorf("unknown tenant acquired %d account states", got)
		}
		operatorTenant, operatorUser := uuid.NewString(), uuid.NewString()
		f.exec(`INSERT INTO commodore.users(id,tenant_id,email,is_active,verified,platform_operator) VALUES($1,$2,$3,true,true,true)`, operatorUser, operatorTenant, operatorUser+"@suspension.test")
		if _, err := suspend(op, operatorTenant, "reason"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("tenant with an active platform operator=%v", err)
		}
		f.exec(`UPDATE commodore.users SET is_active=false WHERE tenant_id=$1 AND id=$2`, operatorTenant, operatorUser)
		if _, err := suspend(op, operatorTenant, "reason"); err != nil {
			t.Errorf("tenant with only an inactive platform operator=%v", err)
		}
		closed, closedUser := uuid.NewString(), uuid.NewString()
		f.exec(`INSERT INTO commodore.users(id,tenant_id,email,is_active) VALUES($1,$2,$3,false)`, closedUser, closed, closedUser+"@suspension.test")
		f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, closed)
		if _, err := suspend(op, closed, "reason"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("suspend a closed tenant=%v", err)
		}
		if _, err := unsuspend(op, closed, "reason"); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("unsuspend a closed tenant=%v", err)
		}
	})

	t.Run("user list", func(t *testing.T) {
		var listed []*commodorepb.TenantUserEntry
		after := ""
		for {
			page, err := f.server.AdminListTenantUsers(op, &commodorepb.AdminListTenantUsersRequest{TenantId: f.tenant, Limit: 2, AfterUserId: after})
			if err != nil {
				t.Fatal(err)
			}
			listed = append(listed, page.GetUsers()...)
			if !page.GetHasMore() {
				break
			}
			after = page.GetUsers()[len(page.GetUsers())-1].GetUserId()
		}
		byID := map[string]*commodorepb.TenantUserEntry{}
		for _, user := range listed {
			byID[user.GetUserId()] = user
		}
		walletUser := byID[f.walletUser]
		if len(listed) != 3 || len(byID) != 3 || walletUser == nil || walletUser.GetEmail() != "" ||
			len(walletUser.GetWallets()) != 1 || walletUser.GetWallets()[0].GetAddress() != f.wallet || walletUser.GetWallets()[0].GetChainType() != "ethereum" ||
			walletUser.GetCreatedAt() == nil || walletUser.GetWallets()[0].GetCreatedAt() == nil {
			t.Fatalf("users=%v", listed)
		}
		if owner := byID[f.owner]; owner.GetEmail() != f.email || !owner.GetIsActive() || len(owner.GetWallets()) != 0 || byID[inactive].GetIsActive() {
			t.Fatalf("owner=%v inactive=%v", owner, byID[inactive])
		}
		if _, err := f.server.AdminListTenantUsers(op, &commodorepb.AdminListTenantUsersRequest{TenantId: f.tenant, Limit: 501}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("oversized page=%v", err)
		}
	})

	before := f.preserved()
	response, err := suspend(op, strings.ToUpper(f.tenant), " operator reason ")
	if err != nil {
		t.Fatal(err)
	}
	if !response.GetSuspended() || !response.GetChanged() || response.GetTenantId() != f.tenant || response.GetSuspendedAt() == nil || response.GetSuspendedBy() != ctxkeys.GetUserID(op) {
		t.Fatalf("suspension=%v", response)
	}
	if got := f.preserved(); got != before {
		t.Fatalf("suspension changed accounts:\nbefore %s\nafter  %s", before, got)
	}
	if got := f.text(`SELECT suspended_by||':'||suspension_reason FROM commodore.tenant_account_states WHERE tenant_id=$1`, f.tenant); got != ctxkeys.GetUserID(op)+":operator reason" {
		t.Fatalf("stored suspension=%q", got)
	}
	if live := countRows(t, db, `SELECT COUNT(*) FROM commodore.refresh_tokens WHERE tenant_id=$1 AND NOT revoked`, f.tenant) +
		countRows(t, db, `SELECT COUNT(*) FROM commodore.auth_sessions WHERE tenant_id=$1 AND revoked_at IS NULL`, f.tenant); live != 0 {
		t.Fatalf("suspension left %d live refresh tokens or sessions", live)
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM commodore.domain_event_outbox WHERE tenant_id=$1 AND event_type='user.sessions_revoked'`, f.tenant); got != 3 {
		t.Fatalf("session revocation events=%d, want one per user", got)
	}
	tenantKey, objectsKey := commodoredb.TenantMediaAuthorityTarget(f.tenant).Key, commodoredb.TenantMediaObjectsAuthorityTarget(f.tenant).Key
	for _, work := range []struct{ lane, key string }{
		{commodoredb.MediaAuthorityLaneIngestRevocation, tenantKey}, {commodoredb.MediaAuthorityLaneEvent, tenantKey}, {commodoredb.MediaAuthorityLaneEvent, objectsKey},
	} {
		if row, ok := readObligation(t, t.Context(), db, work.lane, work.key); !ok || row.status != "pending" {
			t.Errorf("suspension queued no %s work for %s: %+v", work.lane, work.key, row)
		}
	}
	if again, repeatErr := suspend(op, f.tenant, "repeat"); repeatErr != nil || again.GetChanged() || !again.GetSuspended() || f.audits("tenant_suspended") != 1 {
		t.Fatalf("repeated suspension=%v err=%v audits=%d", again, repeatErr, f.audits("tenant_suspended"))
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM commodore.service_event_outbox WHERE event_type='operator_action' AND resource_id=$1
		AND payload->'operatorActionEvent'->>'action'='tenant_suspended' AND payload->>'tenantId' IS NULL AND payload::text NOT LIKE '%operator reason%'`, f.tenant); got != 1 {
		t.Fatalf("operator events of the suspension=%d, want 1", got)
	}
	if state, stateErr := f.server.AdminGetTenantAccountState(op, &commodorepb.AdminGetTenantAccountStateRequest{TenantId: f.tenant}); stateErr != nil ||
		state.GetSuspendedAt() == nil || state.GetSuspendedBy() != ctxkeys.GetUserID(op) || state.GetClosureSync() != closureSyncOpen {
		t.Fatalf("account state=%v err=%v", state, stateErr)
	}
	history, err := f.server.AdminListAccountHistory(op, &commodorepb.AdminListAccountHistoryRequest{TenantId: f.tenant})
	if err != nil || len(history.GetEntries()) != 1 || history.GetEntries()[0].GetAction() != "tenant_suspended" || history.GetEntries()[0].GetReason() != "operator reason" {
		t.Fatalf("history=%v err=%v", history, err)
	}

	// A stop being delivered could reach a cell after the tenant is restored,
	// so the suspension ends only once no stop is in flight.
	queries := commodoredb.New(db)
	claimed, err := queries.ClaimMediaAuthorityObligations(t.Context(), commodoredb.ClaimMediaAuthorityObligationsParams{LeaseMs: 60000, Lane: commodoredb.MediaAuthorityLaneIngestRevocation, BatchSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	var stop commodoredb.ClaimMediaAuthorityObligationsRow
	for _, row := range claimed {
		if row.TargetKey == tenantKey {
			stop = row
		}
	}
	if stop.TargetKey == "" {
		t.Fatalf("tenant stop was not claimable: %v", claimed)
	}
	if _, busyErr := unsuspend(op, f.tenant, "restore"); status.Code(busyErr) != codes.Aborted {
		t.Fatalf("unsuspend during a stop=%v, want Aborted", busyErr)
	}
	if f.audits("tenant_unsuspended") != 0 || countRows(t, db, `SELECT COUNT(*) FROM commodore.tenant_account_states WHERE tenant_id=$1 AND suspended_at IS NOT NULL`, f.tenant) != 1 {
		t.Fatal("refused unsuspension changed the tenant")
	}
	// The cell is unreachable: the attempt ends and waits in backoff.
	if _, err = queries.FailMediaAuthorityObligation(t.Context(), commodoredb.FailMediaAuthorityObligationParams{
		NextAttemptAt: time.Now().Add(-time.Second), LastError: sql.NullString{String: "cell unreachable", Valid: true},
		TargetKey: stop.TargetKey, Lane: stop.Lane, Revision: stop.Revision, ClaimToken: stop.ClaimToken,
	}); err != nil {
		t.Fatal(err)
	}
	if err = queries.ReleaseMediaAuthorityTargetClaim(t.Context(), commodoredb.ReleaseMediaAuthorityTargetClaimParams{TargetKey: stop.TargetKey, Lane: stop.Lane, ClaimToken: stop.ClaimToken}); err != nil {
		t.Fatal(err)
	}
	tenantRevision, _ := readObligation(t, t.Context(), db, commodoredb.MediaAuthorityLaneEvent, tenantKey)
	objectsRevision, _ := readObligation(t, t.Context(), db, commodoredb.MediaAuthorityLaneEvent, objectsKey)
	restored, err := unsuspend(op, f.tenant, "restore")
	if err != nil {
		t.Fatal(err)
	}
	if restored.GetSuspended() || !restored.GetChanged() || restored.GetSuspendedAt() != nil || f.audits("tenant_unsuspended") != 1 {
		t.Fatalf("unsuspension=%v audits=%d", restored, f.audits("tenant_unsuspended"))
	}
	if got := f.preserved(); got != before {
		t.Fatalf("suspend and unsuspend changed accounts:\nbefore %s\nafter  %s", before, got)
	}
	if reclaimed, claimErr := queries.ClaimMediaAuthorityObligations(t.Context(), commodoredb.ClaimMediaAuthorityObligationsParams{LeaseMs: 1000, Lane: commodoredb.MediaAuthorityLaneIngestRevocation, BatchSize: 10}); claimErr != nil {
		t.Fatal(claimErr)
	} else {
		for _, row := range reclaimed {
			if row.TargetKey == tenantKey {
				t.Fatal("a stop queued before the unsuspension is still claimable")
			}
		}
	}
	for _, refresh := range []struct {
		key    string
		before int64
	}{{tenantKey, tenantRevision.revision}, {objectsKey, objectsRevision.revision}} {
		if row, ok := readObligation(t, t.Context(), db, commodoredb.MediaAuthorityLaneEvent, refresh.key); !ok || row.revision <= refresh.before || row.status != "pending" {
			t.Errorf("unsuspension did not refresh %s: %+v", refresh.key, row)
		}
	}
	if session, sessionErr := f.server.ValidateSession(f.service(), &commodorepb.ValidateSessionRequest{Token: f.accessToken}); sessionErr != nil || session.GetValid() {
		t.Fatalf("session from before the suspension=%v err=%v", session, sessionErr)
	}
	if _, refreshErr := f.server.RefreshToken(t.Context(), &commodorepb.RefreshTokenRequest{RefreshToken: f.refreshToken}); status.Code(refreshErr) != codes.Unauthenticated {
		t.Fatalf("refresh token from before the suspension=%v", refreshErr)
	}
	if token, tokenErr := f.server.ValidateAPIToken(f.service(), &commodorepb.ValidateAPITokenRequest{Token: f.apiToken}); tokenErr != nil || !token.GetValid() {
		t.Fatalf("API token after unsuspension=%v err=%v", token, tokenErr)
	}
	if _, loginErr := f.server.WalletLogin(t.Context(), f.walletProof()); loginErr != nil {
		t.Fatalf("wallet sign-in with a NULL email after unsuspension=%v", loginErr)
	}
	if again, repeatErr := unsuspend(op, f.tenant, "repeat"); repeatErr != nil || again.GetChanged() || f.audits("tenant_unsuspended") != 1 {
		t.Fatalf("repeated unsuspension=%v err=%v", again, repeatErr)
	}
}

// A sign-in that passed its account check before the suspension commits its
// session while the suspension waits for that user.
func TestTenantSuspensionRevokesConcurrentSignIn_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	session, err := f.server.issueUserSessionTx(t.Context(), tx, f.owner, f.tenant, SessionContext{AuthMethod: "device_code", ClientID: "cli", DeviceLabel: "terminal"})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, suspendErr := f.server.AdminSuspendTenant(f.operator(), &commodorepb.AdminSuspendTenantRequest{TenantId: f.tenant, Reason: "concurrent sign-in"})
		result <- suspendErr
	}()
	select {
	case early := <-result:
		t.Fatalf("suspension did not wait for the sign-in: %v", early)
	case <-time.After(300 * time.Millisecond):
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-result:
	case <-time.After(10 * time.Second):
		t.Fatal("suspension did not finish")
	}
	if err != nil {
		t.Fatal(err)
	}
	if live := countRows(t, db, `SELECT COUNT(*) FROM commodore.auth_sessions WHERE tenant_id=$1 AND revoked_at IS NULL`, f.tenant); live != 0 {
		t.Fatalf("suspension left %d live sessions", live)
	}
	if _, err = f.server.AdminUnsuspendTenant(f.operator(), &commodorepb.AdminUnsuspendTenantRequest{TenantId: f.tenant, Reason: "restore"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.server.RefreshToken(t.Context(), &commodorepb.RefreshTokenRequest{RefreshToken: session.GetRefreshToken()}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("concurrent sign-in's refresh token after unsuspension=%v", err)
	}
	if response, checkErr := f.server.ValidateSession(f.service(), &commodorepb.ValidateSessionRequest{Token: session.GetToken()}); checkErr != nil || response.GetValid() {
		t.Fatalf("concurrent sign-in's session after unsuspension=%v err=%v", response, checkErr)
	}
}

// suspensionAuthoritySource is an active tenant granted one cluster in cell-a.
type suspensionAuthoritySource struct {
	placementManagementOwnerFixture
}

func (*suspensionAuthoritySource) GetTenantEntitlement(context.Context, string) (*quartermasterpb.GetTenantEntitlementResponse, error) {
	return &quartermasterpb.GetTenantEntitlementResponse{AllowedClusterIds: []string{"official"}, EffectiveAccess: []*clusterpb.TenantClusterPeer{{
		ClusterId: "official", ClusterType: "edge", ClusterClass: "platform_official", AccessActive: true, SubscriptionStatus: "active",
		AccessSource: clusterpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PLATFORM_TIER, ControlCellId: "cell-a",
	}}}, nil
}

func (f *suspensionFixture) signAuthority() {
	f.t.Helper()
	sealKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	owner := &suspensionAuthoritySource{}
	f.server.authorityTenantSource, f.server.authorityBillingSource = owner, owner
	f.server.mediaAuthorityKeyID = "suspension"
	f.server.mediaAuthorityPrivateKey = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	f.server.mediaAuthorityRecipients = sharedauthority.SealRecipientSet{"cell-a": {KeyID: "cell-a-key", PublicKey: sealKey.PublicKey()}}
	f.server.purserClient = nil
}

func (f *suspensionFixture) pullAuthorityID() string {
	return sharedauthority.LiveStreamAuthorityID(f.pullID)
}

func (f *suspensionFixture) compileTenant() error {
	return f.server.withMediaAuthorityCompileFence(withMediaAuthorityInUse(f.t.Context(), true), commodoredb.TenantMediaAuthorityTarget(f.tenant).Key, func(ctx context.Context) error {
		return f.server.compileTenantAuthority(ctx, f.tenant)
	})
}

func (f *suspensionFixture) compilePull() error {
	return f.server.withMediaAuthorityCompileFence(withMediaAuthorityInUse(f.t.Context(), true), commodoredb.LiveStreamMediaAuthorityTarget(f.pullID).Key, func(ctx context.Context) error {
		return f.server.compileLiveStreamAuthority(ctx, f.pullID)
	})
}

func (f *suspensionFixture) publishedTenant() *mediapb.TenantAuthority {
	f.t.Helper()
	payload := &mediapb.TenantAuthority{}
	current, err := commodoredb.New(f.db).GetCurrentMediaAuthorityPayload(f.t.Context(), commodoredb.GetCurrentMediaAuthorityPayloadParams{AuthorityKind: "tenant", AuthorityID: f.tenant})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if err = proto.Unmarshal(current.Payload, payload); err != nil {
		f.t.Fatal(err)
	}
	return payload
}

func (f *suspensionFixture) publishedPull() *mediapb.MediaObjectAuthority {
	f.t.Helper()
	payload := &mediapb.MediaObjectAuthority{}
	current, err := commodoredb.New(f.db).GetCurrentMediaAuthorityPayload(f.t.Context(), commodoredb.GetCurrentMediaAuthorityPayloadParams{AuthorityKind: "media_object", AuthorityID: f.pullAuthorityID()})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if err = proto.Unmarshal(current.Payload, payload); err != nil {
		f.t.Fatal(err)
	}
	return payload
}

func (f *suspensionFixture) wantPull(stage string, active bool) {
	f.t.Helper()
	payload := f.publishedPull()
	if payload == nil {
		f.t.Errorf("%s: pull stream has no authority", stage)
		return
	}
	gotActive := payload.GetLifecycle() == mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE
	if gotActive != active || (len(payload.GetLiveStream().GetSealedCellSecrets()) != 0) != active {
		f.t.Errorf("%s: pull lifecycle=%s sealed secrets=%d, want active=%v", stage, payload.GetLifecycle(), len(payload.GetLiveStream().GetSealedCellSecrets()), active)
	}
}

// fetch returns the lifecycles of the authorities a cell asking for the pull
// stream receives, tenant first.
func (f *suspensionFixture) fetch(cell string) ([]mediapb.AuthorityLifecycle, error) {
	f.t.Helper()
	response, err := f.server.FetchMediaAuthority(f.service(), &commodorepb.FetchMediaAuthorityRequest{ControlCellId: cell,
		Lookup: &commodorepb.FetchMediaAuthorityRequest_InternalName{InternalName: f.pullName}})
	if err != nil {
		return nil, err
	}
	var lifecycles []mediapb.AuthorityLifecycle
	for _, encoded := range response.GetSignedAuthorities() {
		signed := &mediapb.SignedAuthorityEnvelope{}
		if err = proto.Unmarshal(encoded, signed); err != nil {
			f.t.Fatal(err)
		}
		envelope := signed.GetEnvelope()
		if envelope.GetKind() == mediapb.AuthorityKind_AUTHORITY_KIND_TENANT {
			payload := &mediapb.TenantAuthority{}
			if err = proto.Unmarshal(envelope.GetPayload(), payload); err != nil {
				f.t.Fatal(err)
			}
			lifecycles = append(lifecycles, payload.GetLifecycle())
			continue
		}
		payload := &mediapb.MediaObjectAuthority{}
		if err = proto.Unmarshal(envelope.GetPayload(), payload); err != nil {
			f.t.Fatal(err)
		}
		lifecycles = append(lifecycles, payload.GetLifecycle())
	}
	return lifecycles, nil
}

func TestTenantSuspensionAuthority_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()

	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if err := f.compilePull(); err != nil {
		t.Fatal(err)
	}
	f.wantPull("before suspension", true)
	if lifecycles, err := f.fetch("cell-a"); err != nil || len(lifecycles) != 2 || lifecycles[0] != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE || lifecycles[1] != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		t.Fatalf("fetch before suspension=%v err=%v", lifecycles, err)
	}

	// Every dependency of an ordinary compile is down, and the published tenant
	// is still active. The old sealed source must still be withdrawn.
	f.setSuspended(true)
	pullKeys, recipients := f.server.pullSourceEncryptor, f.server.mediaAuthorityRecipients
	f.server.pullSourceEncryptor, f.server.mediaAuthorityRecipients = nil, sharedauthority.SealRecipientSet{"other": {}}
	f.server.purserClient = startPurserEntitlementFake(t, &purserEntitlementFake{subscription: func(context.Context, *purserpb.GetSubscriptionRequest) (*purserpb.GetSubscriptionResponse, error) {
		return nil, status.Error(codes.Unavailable, "process dependency down")
	}})
	if err := f.compilePull(); err != nil {
		t.Errorf("withdrawing a suspended source depends on compiling it: %v", err)
	}
	f.wantPull("suspended with every dependency down", false)
	f.server.pullSourceEncryptor, f.server.mediaAuthorityRecipients, f.server.purserClient = pullKeys, recipients, nil

	// A cell asking now must not be handed the active tenant that is still
	// current and valid.
	if lifecycles, err := f.fetch("cell-a"); err != nil || len(lifecycles) == 0 {
		t.Errorf("fetch while suspended=%v err=%v, want inactive authorities", lifecycles, err)
	} else {
		for _, lifecycle := range lifecycles {
			if lifecycle != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE {
				t.Errorf("fetch while suspended returned %v", lifecycles)
				break
			}
		}
	}
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if tenant := f.publishedTenant(); tenant.GetLifecycle() != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE || tenant.GetDecisionReason() != "tenant_inactive" || len(tenant.GetEffectiveClusterGrants()) != 0 {
		t.Errorf("suspended tenant authority=%v", tenant)
	}
	if err := f.compilePull(); err != nil {
		t.Fatal(err)
	}
	f.wantPull("suspended and settled", false)

	f.setSuspended(false)
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if tenant := f.publishedTenant(); tenant.GetLifecycle() != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE || len(tenant.GetEffectiveClusterGrants()) != 1 {
		t.Errorf("restored tenant authority=%v", tenant)
	}
	if err := f.compilePull(); err != nil {
		t.Fatal(err)
	}
	f.wantPull("after the suspension", true)
}

// A cell whose pair is out of date is answered with the current pair. While
// the suspension's compile is still owed, that pair is the active one.
func TestTenantSuspensionPublisherLease_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if err := f.server.compileLiveStreamAuthority(withMediaAuthorityInUse(t.Context(), true), f.pushID); err != nil {
		t.Fatal(err)
	}
	acquire := func() *commodorepb.PublisherLeaseResponse {
		t.Helper()
		response, err := f.server.AcquirePublisherLease(f.service(), &commodorepb.PublisherLeaseRequest{
			TenantId: f.tenant, StreamId: f.pushID, InternalName: f.pushName, ClusterId: "official", ControlCellId: "cell-a", NodeId: "node", ExecutionToken: "execution",
			TenantAuthorityVersion: 99, ObjectAuthorityVersion: 99, TenantPayloadSha256: make([]byte, 32), ObjectPayloadSha256: make([]byte, 32),
		})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	if response := acquire(); len(response.GetSignedAuthorities()) != 2 {
		t.Fatalf("active tenant with an outdated pair=%v", response)
	}
	f.setSuspended(true)
	if response := acquire(); response.GetOutcome() != commodorepb.PublisherLeaseOutcome_PUBLISHER_LEASE_OUTCOME_DENIED || len(response.GetSignedAuthorities()) != 0 {
		t.Fatalf("suspended tenant: outcome=%s authorities=%d, want a denial without authorities", response.GetOutcome(), len(response.GetSignedAuthorities()))
	}
}

// An artifact's authority is refused on its own too, not only through the
// tenant's authority.
func TestTenantSuspensionRefusesArtifactAuthority_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()
	artifactID := uuid.NewString()
	f.exec(`INSERT INTO commodore.vod_assets(id,tenant_id,user_id,vod_hash,internal_name,playback_id,filename,origin_cluster_id,requires_auth)
		VALUES($1::text::uuid,$2,$3,replace($1::text,'-',''),$1::text,$1::text,'asset.mp4','official',false)`, artifactID, f.tenant, f.owner)
	compile := func() error {
		return f.server.withMediaAuthorityCompileFence(withMediaAuthorityInUse(t.Context(), true), commodoredb.ArtifactMediaAuthorityTarget(artifactID).Key, func(ctx context.Context) error {
			return f.server.compileArtifactAuthority(ctx, artifactID)
		})
	}
	lifecycle := func() mediapb.AuthorityLifecycle {
		t.Helper()
		current, err := commodoredb.New(db).GetCurrentMediaAuthorityPayload(t.Context(), commodoredb.GetCurrentMediaAuthorityPayloadParams{AuthorityKind: "media_object", AuthorityID: sharedauthority.ArtifactAuthorityID(artifactID)})
		if err != nil {
			t.Fatal(err)
		}
		payload := &mediapb.MediaObjectAuthority{}
		if err = proto.Unmarshal(current.Payload, payload); err != nil {
			t.Fatal(err)
		}
		return payload.GetLifecycle()
	}
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []struct {
		suspended bool
		want      mediapb.AuthorityLifecycle
	}{
		{false, mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE},
		{true, mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE},
		{false, mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE},
	} {
		f.setSuspended(stage.suspended)
		if err := compile(); err != nil {
			t.Fatal(err)
		}
		if got := lifecycle(); got != stage.want {
			t.Fatalf("suspended=%v artifact lifecycle=%s, want %s", stage.suspended, got, stage.want)
		}
	}
}

// A tenant that was never compiled has no authority to withdraw. Its first
// compile, whatever asks for it, must not publish an active one.
func TestTenantSuspensionNeverCompiledTenant_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()
	f.setSuspended(true)
	if lifecycles, err := f.fetch("cell-a"); err != nil || len(lifecycles) != 0 {
		t.Errorf("fetch for a never compiled tenant=%v err=%v, want no authority", lifecycles, err)
	}
	if err := f.compileTenant(); err != nil {
		t.Errorf("tenant compile=%v", err)
	}
	if err := f.compilePull(); err != nil {
		t.Errorf("pull compile=%v", err)
	}
	if tenant, pull := f.publishedTenant(), f.publishedPull(); tenant != nil || pull != nil {
		t.Errorf("suspension published tenant=%v pull=%v for a tenant that had none", tenant, pull)
	}
	response, err := f.server.ResolvePullSourceByInternalName(f.service(), &commodorepb.ResolvePullSourceByInternalNameRequest{InternalName: f.pullName})
	if err != nil || response.GetEnabled() || response.GetSourceUri() != "" {
		t.Errorf("connected pull source of a never compiled suspended tenant=%v err=%v", response, err)
	}
	f.setSuspended(false)
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if err := f.compilePull(); err != nil {
		t.Fatal(err)
	}
	f.wantPull("first compile after the suspension", true)
}

func TestTenantSuspensionStop_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyB)
	f.exec(`UPDATE commodore.streams SET active_ingest_cluster_id='suspension-cell' WHERE id=$1`, f.pushID)
	live := &liveAccountIngest{live: map[string]bool{f.pushName: true}}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	foghornpb.RegisterTenantControlServiceServer(rpc, live)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(rpc.Stop)
	f.server.foghornPool = foghornclient.NewPool(foghornclient.PoolConfig{Logger: logrus.New(), AllowInsecure: true})
	t.Cleanup(func() { _ = f.server.foghornPool.Close() })
	f.server.foghornDiscovery.Store("suspension-cell", &foghornDiscoveryEntry{addrs: []string{listener.Addr().String()}, at: time.Now()})
	stop := commodoredb.ClaimMediaAuthorityObligationsRow{Lane: commodoredb.MediaAuthorityLaneIngestRevocation, TargetKind: commodoredb.MediaAuthorityTargetTenant,
		TargetKey: commodoredb.TenantMediaAuthorityTarget(f.tenant).Key, TenantID: f.tenant}

	// The stop was queued by a suspension that has since ended.
	f.setSuspended(false)
	if err = f.server.compileMediaAuthorityObligation(t.Context(), stop); err != nil {
		t.Fatal(err)
	}
	if !live.active(f.pushName) {
		t.Error("a stop from an ended suspension disconnected the restored tenant")
	}
	f.setSuspended(true)
	if err = f.server.compileMediaAuthorityObligation(t.Context(), stop); err != nil {
		t.Fatal(err)
	}
	if live.active(f.pushName) {
		t.Error("the suspended tenant's publisher was not stopped")
	}
}

// Delegated calls of a tenant share one cached suspension read, so the
// operator RPCs must clear it: a suspension refuses the next delegated call on
// this replica, and its end admits the next one, without waiting for the TTL.
func TestTenantSuspensionReachesDelegatedCallsAtOnce_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	delegated := func() error {
		return f.call(f.delegatedAPIToken(), commodorepb.StreamService_UpdateStream_FullMethodName, func(context.Context, any) (any, error) {
			return nil, nil
		})
	}
	if err := delegated(); err != nil {
		t.Fatalf("delegated call before suspension: %v", err)
	}
	if _, err := f.server.AdminSuspendTenant(f.operator(), &commodorepb.AdminSuspendTenantRequest{TenantId: f.tenant, Reason: "cache"}); err != nil {
		t.Fatal(err)
	}
	if err := delegated(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delegated call right after suspension = %v, want PermissionDenied", err)
	}
	if _, err := f.server.AdminUnsuspendTenant(f.operator(), &commodorepb.AdminUnsuspendTenantRequest{TenantId: f.tenant, Reason: "cache"}); err != nil {
		t.Fatal(err)
	}
	if err := delegated(); err != nil {
		t.Fatalf("delegated call right after the suspension ended: %v", err)
	}
}
