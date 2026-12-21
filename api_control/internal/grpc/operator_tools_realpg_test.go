//go:build schema_verify

package grpc

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestSharedAccountFacts_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := operatorJWTCtx()
	keys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logrus.New(), fieldEncryptor: keys}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	user := func(tenant, email string) string {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO commodore.users (id, tenant_id, email, is_active) VALUES ($1, $2, NULLIF($3, ''), true)`, id, tenant, email)
		return id
	}
	session := func(tenant, userID, address string) {
		t.Helper()
		exec(`INSERT INTO commodore.auth_sessions (tenant_id, user_id, auth_method, client_id, created_ip, last_ip, idle_expires_at, absolute_expires_at)
			VALUES ($1, $2, 'wallet', 'web', $3, $3, NOW() + INTERVAL '1 day', NOW() + INTERVAL '2 days')`, tenant, userID, address)
	}
	target := func(tenant, userID, uri string) {
		t.Helper()
		sealed, sealErr := keys.Encrypt(uri)
		if sealErr != nil {
			t.Fatal(sealErr)
		}
		stream := uuid.NewString()
		exec(`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title) VALUES ($1, $2, $3, $4, $5, $6, 'x')`,
			stream, tenant, userID, "sk_"+stream, "pb"+stream[:8], stream)
		exec(`INSERT INTO commodore.push_targets (tenant_id, stream_id, platform, name, target_uri) VALUES ($1, $2, 'custom', 'x', $3)`, tenant, stream, sealed)
	}

	const alone = "5eed0012-0000-4000-8000-00000000000f"
	subject := user(factsTenant, "First.Last@gmail.com")
	otherA, otherB := user(factsOtherA, "firstlast+two@gmail.com"), user(factsOtherB, "someone@gmail.com")
	unrelated := user(alone, "someone@mail.example.net")
	const wallet = "0x52908400098527886E0F7030069857D2E4169EE7"
	exec(`INSERT INTO commodore.wallet_identities (wallet_address, chain_type, tenant_id, user_id) VALUES ($1, 'ethereum', $2, $3), ($1, 'base', $4, $5)`,
		wallet, factsTenant, subject, factsOtherA, otherA)
	session(factsTenant, subject, "192.0.2.9")
	session(factsTenant, subject, "")
	session(factsOtherA, otherA, "192.0.2.9")
	session(factsOtherA, otherA, "192.0.2.9")
	session(factsOtherB, otherB, "192.0.2.9")
	session(alone, unrelated, "")
	target(factsTenant, subject, "rtmp://relay.example/app/key-one")
	target(factsOtherB, otherB, "rtmps://Relay.example:443/app/key-two")
	target(alone, unrelated, "rtmp://elsewhere.example/app/key-three")

	resp, err := s.AdminListSharedAccountFacts(ctx, &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, fact := range resp.GetFacts() {
		if int(fact.GetOtherTenants()) != len(fact.GetTenantIds()) || fact.GetTenantIdsTruncated() {
			t.Errorf("fact %+v does not list its %d tenants", fact, fact.GetOtherTenants())
		}
		got[fact.GetKind()+" "+fact.GetValue()] = fact.GetTenantIds()
	}
	want := map[string][]string{
		"sign_in_address 192.0.2.9":         {factsOtherA, factsOtherB},
		"wallet " + wallet:                  {factsOtherA},
		"email_mailbox firstlast@gmail.com": {factsOtherA},
		"email_domain gmail.com":            {factsOtherA, factsOtherB},
		"restream_host relay.example":       {factsOtherB},
	}
	if len(got) != len(want) {
		t.Errorf("facts = %v, want %v", got, want)
	}
	for key, ids := range want {
		if !slices.Equal(got[key], ids) {
			t.Errorf("%s shared by %v, want %v", key, got[key], ids)
		}
	}

	page, err := s.AdminListSharedAccountFacts(ctx, &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant, Kinds: []string{factMailDomain}, Value: "gmail.com", Limit: 1})
	if err != nil || len(page.GetFacts()) != 1 || !page.GetFacts()[0].GetTenantIdsTruncated() || !slices.Equal(page.GetFacts()[0].GetTenantIds(), []string{factsOtherA}) {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	page, err = s.AdminListSharedAccountFacts(ctx, &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant, Kinds: []string{factMailDomain}, Value: "gmail.com", Limit: 1, AfterTenantId: factsOtherA})
	if err != nil || len(page.GetFacts()) != 1 || page.GetFacts()[0].GetTenantIdsTruncated() || page.GetFacts()[0].GetOtherTenants() != 2 || !slices.Equal(page.GetFacts()[0].GetTenantIds(), []string{factsOtherB}) {
		t.Fatalf("last page = %+v, %v; want the count of every tenant and the rest of the IDs", page, err)
	}

	for _, tc := range []struct {
		entryType, value string
		want             int64
	}{
		{"email_domain", "gmail.com", 3}, {"email_domain", "example.net", 1}, {"email_domain", "ample.net", 0},
		{"email", "f.irstlast@gmail.com", 2}, {"wallet_address", wallet, 2}, {"wallet_address", ethAddr, 0},
	} {
		preview, previewErr := s.AdminPreviewAccountBlock(ctx, &commodorepb.AdminPreviewAccountBlockRequest{EntryType: tc.entryType, Value: tc.value})
		if previewErr != nil || preview.GetTenantCount() != tc.want || int64(len(preview.GetTenantIds())) != tc.want {
			t.Errorf("preview %s %s = %+v, %v; want %d tenants", tc.entryType, tc.value, preview, previewErr, tc.want)
		}
	}
}

func TestSignupPauseLifecycle_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := operatorJWTCtx()
	s := &CommodoreServer{db: db, logger: logrus.New()}
	refused := func(method string) bool { return s.refuseNewAccount(ctx, method, "192.0.2.9") != nil }
	if refused(signupMethodWallet) || refused(signupMethodEmail) {
		t.Fatal("sign-ups are refused without a pause")
	}
	if _, err := s.AdminPauseSignups(ctx, &commodorepb.AdminPauseSignupsRequest{Methods: []string{"wallet"}, Reason: "wave", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if !refused(signupMethodWallet) || refused(signupMethodEmail) {
		t.Fatal("a wallet pause must refuse wallet sign-ups only")
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.signup_pauses SET expires_at = NOW() - INTERVAL '1 second'`); err != nil {
		t.Fatal(err)
	}
	if refused(signupMethodWallet) {
		t.Fatal("an expired pause still refuses sign-ups")
	}
	if _, err := s.AdminPauseSignups(ctx, &commodorepb.AdminPauseSignupsRequest{Methods: []string{"wallet", "email"}, Reason: "again", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}); err != nil {
		t.Fatal(err)
	}
	resp, err := s.AdminResumeSignups(ctx, &commodorepb.AdminResumeSignupsRequest{Methods: []string{"wallet"}, Reason: "over"})
	if err != nil || len(resp.GetPauses()) != 1 || resp.GetPauses()[0].GetMethod() != signupMethodEmail {
		t.Fatalf("resume = %+v, %v; want only email left paused", resp, err)
	}
	if refused(signupMethodWallet) || !refused(signupMethodEmail) {
		t.Fatal("resuming wallet sign-ups must leave email paused")
	}
	var audited int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commodore.platform_blocklist_audit WHERE entry_type = 'signup_pause'`).Scan(&audited); err != nil || audited != 4 {
		t.Fatalf("audited %d changes, %v; want 4", audited, err)
	}
}

func TestTenantWatchLifecycle_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := operatorJWTCtx()
	s := &CommodoreServer{db: db, logger: logrus.New()}
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users (tenant_id, email, is_active) VALUES ($1, 'a@example.com', true)`, watchedTenantID); err != nil {
		t.Fatal(err)
	}
	watch := func() *commodorepb.AdminWatchTenantResponse {
		t.Helper()
		resp, err := s.AdminWatchTenant(ctx, watchRequest())
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	first, again := watch(), watch()
	if !first.GetCreated() || again.GetCreated() || !again.GetWatch().GetAddedAt().AsTime().Equal(first.GetWatch().GetAddedAt().AsTime()) {
		t.Fatalf("first = %+v, again = %+v; want one watch that keeps its start", first, again)
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.tenant_watches SET expires_at = NOW() - INTERVAL '1 second'`); err != nil {
		t.Fatal(err)
	}
	if list, err := s.AdminListWatchedTenants(ctx, &commodorepb.AdminListWatchedTenantsRequest{}); err != nil || len(list.GetTenants()) != 0 {
		t.Fatalf("list = %+v, %v; want no unexpired watch", list, err)
	}
	if renewed := watch(); !renewed.GetCreated() || !renewed.GetWatch().GetAddedAt().AsTime().After(first.GetWatch().GetAddedAt().AsTime()) {
		t.Fatalf("renewed = %+v; want a new start after the old watch expired", renewed)
	}
	if _, err := s.AdminUnwatchTenant(ctx, &commodorepb.AdminUnwatchTenantRequest{TenantId: watchedTenantID, Reason: "over"}); err != nil {
		t.Fatal(err)
	}
	var state sql.NullTime
	err := db.QueryRowContext(ctx, `SELECT suspended_at FROM commodore.tenant_account_states WHERE tenant_id = $1`, watchedTenantID).Scan(&state)
	if err != nil || state.Valid {
		t.Fatalf("a watch changed the tenant's access: %v, %v", state, err)
	}
	var actions int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commodore.operator_account_audit WHERE tenant_id = $1 AND action LIKE 'tenant_watch_%'`, watchedTenantID).Scan(&actions); err != nil || actions != 4 {
		t.Fatalf("audited %d watch changes, %v; want 4", actions, err)
	}
}
