//go:build schema_verify

package grpc

import (
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
)

// Ending a suspension restores sign-in only. Everything containment revoked or
// disabled stays that way, and the inventory still reports none of it as usable.
func TestUnsuspendKeepsContainment_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	op, stream := f.operator(), uuid.NewString()
	token, key, target := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,internal_name,stream_key,playback_id,title) VALUES($1,$2,$3,$4::text,$4::text,$5,'contained')`, stream, f.tenant, f.owner, "contained-"+stream, "contained-"+stream[:8])
	f.exec(`INSERT INTO commodore.api_tokens(id,tenant_id,user_id,token_value,token_name) VALUES($1,$2,$3,$4,'contained')`, token, f.tenant, f.owner, token)
	f.exec(`INSERT INTO commodore.signing_keys(id,tenant_id,kid,name,public_key_pem) VALUES($1,$2,$3,'contained','pem')`, key, f.tenant, key)
	f.exec(`INSERT INTO commodore.push_targets(id,tenant_id,stream_id,platform,name,target_uri) VALUES($1,$2,$3,'custom','contained','unreadable')`, target, f.tenant, stream)

	if _, err := f.server.AdminSuspendTenant(op, &commodorepb.AdminSuspendTenantRequest{TenantId: f.tenant, Reason: "abuse"}); err != nil {
		t.Fatal(err)
	}
	for id, call := range map[string]string{token: "api token", key: "signing key", target: "push target"} {
		for _, wantChanged := range []bool{true, false} {
			result, err := containmentCalls(f.server)[call](op, f.tenant, id, "abuse")
			if err != nil || result.GetChanged() != wantChanged {
				t.Fatalf("%s: result=%v err=%v, want changed=%t", call, result, err, wantChanged)
			}
		}
	}
	if _, err := f.server.AdminRevokeTenantSessions(op, &commodorepb.AdminRevokeTenantSessionsRequest{TenantId: f.tenant, Reason: "abuse"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.server.AdminBlockStream(op, &commodorepb.AdminStreamModerationRequest{Stream: stream, Reason: "abuse"}); err != nil {
		t.Fatal(err)
	}
	// No worker runs here; an unconfirmed stop would only delay the unsuspend.
	if _, err := f.server.AdminUnsuspendTenant(op, &commodorepb.AdminUnsuspendTenantRequest{TenantId: f.tenant, Reason: "appeal"}); err != nil {
		t.Fatal(err)
	}

	state, err := f.server.AdminGetTenantContainment(op, &commodorepb.AdminGetTenantContainmentRequest{TenantId: f.tenant})
	if err != nil {
		t.Fatal(err)
	}
	if state.GetSuspended() || state.GetLiveSessions() != 0 || state.GetLiveRefreshTokens() != 0 || len(state.GetActiveSigningKeys()) != 0 || state.GetPendingKeyInvalidations() != 1 {
		t.Fatalf("after unsuspend: %v", state)
	}
	targets, err := f.server.AdminListTenantEnabledPushTargets(op, &commodorepb.AdminListTenantEnabledPushTargetsRequest{TenantId: f.tenant})
	if err != nil || len(targets.GetPushTargets()) != 0 {
		t.Fatalf("push targets=%v err=%v", targets, err)
	}
	streams, err := f.server.AdminListTenantStreams(op, &commodorepb.AdminListTenantStreamsRequest{TenantId: f.tenant})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range streams.GetStreams() {
		if entry.GetStreamId() == stream && !entry.GetOperatorBlocked() {
			t.Fatal("the stream block did not survive the unsuspend")
		}
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM commodore.api_tokens WHERE id=$1 AND is_active`, token); got != 0 {
		t.Fatal("the API token became active again")
	}
	for _, action := range []string{"api_token_revoked", "signing_key_revoked", "push_target_disabled", "stream_blocked"} {
		if got := f.audits(action); got != 1 {
			t.Errorf("%s audit rows=%d, want 1", action, got)
		}
	}
}
