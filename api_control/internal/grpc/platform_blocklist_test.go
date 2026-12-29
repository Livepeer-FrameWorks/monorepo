package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	blockedEntryID = "70000000-0000-4000-8000-0000000000b1"
	ethAddr        = "0xd8da6bf26964af9d7eed9e03e53415d37aa96045"
)

var blocklistEntryColumns = []string{"id", "entry_type", "value", "reason", "created_by", "created_at", "expires_at", "source_tenant_id", "cause"}

func expectEmailNotBlocked(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FindBlockedEmailEntries").WillReturnRows(sqlmock.NewRows(blockedEmailColumns))
}

func expectEmailBlocked(mock sqlmock.Sqlmock, entryType, value string) {
	mock.ExpectQuery("FindBlockedEmailEntries").WillReturnRows(
		sqlmock.NewRows(blockedEmailColumns).AddRow(blockedEntryID, entryType, value, value))
}

func expectWalletNotBlocked(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FindActiveBlocklistEntry").WithArgs("wallet_address", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows(blocklistEntryColumns))
}

func expectNoBlockedValues(mock sqlmock.Sqlmock, entryType string) {
	mock.ExpectQuery("ListActiveBlocklistValues").WithArgs(entryType, "", blocklistValuePageSize).
		WillReturnRows(sqlmock.NewRows([]string{"id", "entry_type", "value"}))
}

func expectBlockedValue(mock sqlmock.Sqlmock, entryType, value string) {
	mock.ExpectQuery("ListActiveBlocklistValues").WithArgs(entryType, "", blocklistValuePageSize).
		WillReturnRows(sqlmock.NewRows([]string{"id", "entry_type", "value"}).AddRow(blockedEntryID, entryType, value))
}

func registerRequest(email string) *commodorepb.RegisterRequest {
	return &commodorepb.RegisterRequest{Email: email, Password: "pw", HumanCheck: "human", Behavior: goodBehavior(), TermsVersion: currentTermsVersion}
}

func TestRegisterRefusesBlockedIdentifiers(t *testing.T) {
	t.Run("email", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		expectEmailBlocked(mock, "email", "pirate@example.com")
		resp, err := s.Register(context.Background(), registerRequest("Pirate+x@example.com"))
		if err != nil || resp.GetSuccess() || resp.GetMessage() != grpcutil.SignupRefusedMessage {
			t.Fatalf("blocked email registration = %+v, %v; want the generic refusal", resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("email_domain", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FindBlockedEmailEntries").WithArgs("someone@mail.pirate.example", `{"mail.pirate.example","pirate.example","example"}`).
			WillReturnRows(sqlmock.NewRows(blockedEmailColumns).AddRow(blockedEntryID, "email_domain", "pirate.example", "someone@mail.pirate.example"))
		resp, err := s.Register(context.Background(), registerRequest("someone@mail.pirate.example"))
		if err != nil || resp.GetSuccess() || resp.GetMessage() != grpcutil.SignupRefusedMessage {
			t.Fatalf("blocked domain registration = %+v, %v; want the generic refusal", resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("signup_cidr", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		expectEmailNotBlocked(mock)
		expectSignupsPaused(mock, "email", false)
		expectBlockedValue(mock, "signup_cidr", "203.0.113.0/24")
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-client-ip", "203.0.113.77"))
		resp, err := s.Register(ctx, registerRequest("new@example.com"))
		if err != nil || resp.GetSuccess() || resp.GetMessage() != grpcutil.NetworkRefusedMessage {
			t.Fatalf("blocked network registration = %+v, %v; want the generic refusal", resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("blocklist_unreadable_fails_closed", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FindBlockedEmailEntries").WillReturnError(context.DeadlineExceeded)
		_, err := s.Register(context.Background(), registerRequest("new@example.com"))
		wantCode(t, err, codes.Unavailable)
	})
}

func TestWalletPathsRefuseBlockedWallet(t *testing.T) {
	normalized, err := auth.NormalizeEthAddress(ethAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("get_or_create", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		mock.ExpectQuery("FindActiveBlocklistEntry").WithArgs("wallet_address", normalized).
			WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "wallet_address", normalized, "abuse", "op", time.Now(), nil, nil, "abuse"))
		_, err := s.GetOrCreateWalletUser(context.Background(), &commodorepb.GetOrCreateWalletUserRequest{
			ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
		})
		if !grpcutil.IsSignupRefused(err) {
			t.Fatalf("blocked wallet = %v, want the typed refusal", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("new_wallet_from_blocked_network", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		expectWalletNotBlocked(mock)
		mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
		expectSignupsPaused(mock, "wallet", false)
		expectBlockedValue(mock, "signup_cidr", "2001:db8::/32")
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-client-ip", "2001:db8::5"))
		_, err := s.GetOrCreateWalletUser(ctx, &commodorepb.GetOrCreateWalletUserRequest{
			ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
		})
		if !grpcutil.IsNetworkRefused(err) {
			t.Fatalf("blocked network = %v, want the typed refusal", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestValidateAPITokenRefusesABlockedWallet(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("wallet-token")).WillReturnRows(
		sqlmock.NewRows(apiTokenContextColumns).
			AddRow("token-id", "user-id", hotPathTenant, "{streams:read}", "user@example.com", "admin", false, false, true, true, false))
	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ValidateAPIToken(context.Background(), &commodorepb.ValidateAPITokenRequest{Token: "wallet-token"})
	if err != nil || resp.GetValid() || !resp.GetAccountDeactivated() {
		t.Fatalf("validate = %+v, %v; want a blocked wallet's token refused", resp, err)
	}
}

func TestDestinationHostsRefusedWhenBlocked(t *testing.T) {
	t.Run("push_target_subdomain", func(t *testing.T) {
		s, mock, _, done := newPushTargetTestServer(t)
		defer done()
		expectBlockedValue(mock, "target_host", "pirate-cdn.example")
		_, err := s.CreatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.CreatePushTargetRequest{
			StreamId: someStreamID, Name: "n", TargetUri: "rtmp://ingest.Pirate-CDN.example/live/key",
		})
		wantCode(t, err, codes.PermissionDenied)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("push_target_update", func(t *testing.T) {
		s, mock, _, done := newPushTargetTestServer(t)
		defer done()
		expectBlockedValue(mock, "target_host", "pirate-cdn.example")
		uri := "srt://pirate-cdn.example:9000"
		_, err := s.UpdatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdatePushTargetRequest{Id: somePushTargetID, TargetUri: &uri})
		wantCode(t, err, codes.PermissionDenied)
	})
	t.Run("pull_source_create", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		s.streamAdmissionBilling = trustBilling{}
		expectBlockedValue(mock, "target_host", "pirate-cdn.example")
		_, err := s.CreateStream(ctxAs("u1", testTenantID, "owner"), &commodorepb.CreateStreamRequest{
			Title: "pull", IngestMode: "pull", PullSource: &commodorepb.PullSourceInput{SourceUri: "https://pirate-cdn.example/live/match.m3u8"},
		})
		wantCode(t, err, codes.PermissionDenied)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("playback_webhook", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		s.webhookDestinationPolicy = resolvingPolicy("93.184.216.34")
		expectBlockedValue(mock, "target_host", "pirate-cdn.example")
		_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), &commodorepb.SetPlaybackPolicyRequest{
			StreamId: someStreamID, Type: "webhook", Webhook: &commodorepb.PlaybackWebhookPolicy{Url: "https://hooks.Pirate-CDN.example/access", SecretPt: "secret"},
		})
		wantCode(t, err, codes.PermissionDenied)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unrelated_host_passes", func(t *testing.T) {
		s, mock, done := newMockServer(t)
		defer done()
		expectBlockedValue(mock, "target_host", "pirate-cdn.example")
		if err := s.refuseBlockedTargetURI(context.Background(), blocklistPointPullSource, "rtmp://notpirate-cdn.example/live"); err != nil {
			t.Fatalf("unrelated host refused: %v", err)
		}
	})
}

// Each type's entries are read a bounded page at a time; a full page is
// followed by the page after its last value, so no entry past the first page
// is dropped.
func TestListEnforcedBlocklistReadsEveryPage(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	columns := []string{"id", "entry_type", "value"}
	full := sqlmock.NewRows(columns)
	for i := range blocklistValuePageSize {
		full.AddRow(blockedEntryID, "publisher_cidr", fmt.Sprintf("10.%d.%d.0/24", i/256, i%256))
	}
	last := fmt.Sprintf("10.%d.%d.0/24", (blocklistValuePageSize-1)/256, (blocklistValuePageSize-1)%256)
	mock.ExpectQuery("ListActiveBlocklistValues").WithArgs("publisher_cidr", "", blocklistValuePageSize).WillReturnRows(full)
	mock.ExpectQuery("ListActiveBlocklistValues").WithArgs("publisher_cidr", last, blocklistValuePageSize).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(blockedEntryID, "publisher_cidr", "198.51.100.0/24"))
	mock.ExpectQuery("ListActiveBlocklistValues").WithArgs("target_host", "", blocklistValuePageSize).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(blockedEntryID, "target_host", "pirate-cdn.example"))
	resp, err := s.ListEnforcedBlocklist(context.Background(), &commodorepb.ListEnforcedBlocklistRequest{
		EntryTypes: []string{"target_host", "publisher_cidr", "target_host"},
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := resp.GetEntries()
	if len(entries) != blocklistValuePageSize+2 {
		t.Fatalf("entries = %d, want %d", len(entries), blocklistValuePageSize+2)
	}
	if entries[blocklistValuePageSize].GetValue() != "198.51.100.0/24" || entries[blocklistValuePageSize+1].GetValue() != "pirate-cdn.example" {
		t.Fatalf("tail entries = %v, %v", entries[blocklistValuePageSize], entries[blocklistValuePageSize+1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminAddBlocklistEntryAuditsTheInsert(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	mock.ExpectBegin()
	mock.ExpectQuery("InsertBlocklistEntry").WithArgs("publisher_cidr", "198.51.100.0/24", "pirated football", "op-user", nil, nil, "abuse").
		WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "publisher_cidr", "198.51.100.0/24", "pirated football", "op-user", time.Now(), nil, nil, "abuse"))
	mock.ExpectExec("RecordBlocklistAudit").WithArgs(blockedEntryID, "publisher_cidr", "198.51.100.0/24", "added", "op-user", "pirated football", nil, nil, "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOperatorAction(mock, "blocklist_entry", blockedEntryID, "blocklist_entry_added", "pirated football", "198.51.100")
	mock.ExpectCommit()
	resp, err := s.AdminAddBlocklistEntry(ctx, &commodorepb.AdminAddBlocklistEntryRequest{
		EntryType: "publisher_cidr", Value: "198.51.100.9/24", Reason: "pirated football",
	})
	if err != nil || !resp.GetCreated() || resp.GetEntry().GetValue() != "198.51.100.0/24" {
		t.Fatalf("add = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminBlocklistRequiresPlatformOperator(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAs("u1", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	_, err := s.AdminAddBlocklistEntry(ctx, &commodorepb.AdminAddBlocklistEntryRequest{EntryType: "email", Value: "a@b.c", Reason: "x"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant owner add = %v, want PermissionDenied", err)
	}
}

// Closing a tenant blocks the wallets it is about to unbind, in their
// checksummed form, so the same wallet cannot sign up again.
func TestClosedTenantWalletsStayBlocked(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	normalized, err := auth.NormalizeEthAddress(ethAddr)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("ListTenantWalletAddresses").WithArgs(testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"wallet_address"}).AddRow(ethAddr))
	mock.ExpectQuery("InsertBlocklistEntry").
		WithArgs("wallet_address", normalized, "account closed: piracy", "op-user", nil, testTenantID, "closure").
		WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "wallet_address", normalized, "account closed: piracy", "op-user", time.Now(), nil, testTenantID, "closure"))
	mock.ExpectExec("RecordBlocklistAudit").
		WithArgs(blockedEntryID, "wallet_address", normalized, "added", "op-user", "account closed: piracy", nil, testTenantID, "closure").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := blockClosedTenantWalletsTx(context.Background(), commodoredb.New(db), testTenantID, "piracy", "op-user"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// suspend --block stores the tenant's wallet in checksummed form, its mailbox
// in canonical form and each publisher address once, keeps an existing entry
// unchanged, and reports an unparseable address as skipped.
func TestAdminBlockTenantIdentifiersBlocksWalletsMailboxesAndPublishers(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	normalized, err := auth.NormalizeEthAddress(ethAddr)
	if err != nil {
		t.Fatal(err)
	}
	const tenant = "11111111-2222-3333-4444-555555555555"
	mock.ExpectBegin()
	mock.ExpectQuery("ListTenantBlockableIdentifiers").WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"entry_type", "value"}).
			AddRow("wallet_address", ethAddr).AddRow("email", "pirate@gmail.com"))
	insert := func(entryType, value string) {
		mock.ExpectQuery("InsertBlocklistEntry").WithArgs(entryType, value, "piracy", "op-user", nil, tenant, "abuse").
			WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, entryType, value, "piracy", "op-user", time.Now(), nil, tenant, "abuse"))
		mock.ExpectExec("RecordBlocklistAudit").WithArgs(blockedEntryID, entryType, value, "added", "op-user", "piracy", nil, tenant, "abuse").
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	insert("wallet_address", normalized)
	insert("email", "pirate@gmail.com")
	insert("publisher_cidr", "203.0.113.9/32")
	mock.ExpectQuery("InsertBlocklistEntry").WithArgs("publisher_cidr", "198.51.100.4/32", "piracy", "op-user", nil, tenant, "abuse").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("FindActiveBlocklistEntry").
		WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "publisher_cidr", "198.51.100.4/32", "earlier", "op-user", time.Now(), nil, nil, "abuse"))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, "op-user", tenant, "tenant_identifiers_blocked", "piracy (3 added)").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOperatorAction(mock, "tenant", tenant, "tenant_identifiers_blocked", "piracy", "203.0.113", "pirate@")
	mock.ExpectCommit()
	resp, err := s.AdminBlockTenantIdentifiers(ctx, &commodorepb.AdminBlockTenantIdentifiersRequest{
		TenantId: tenant, Reason: "piracy", PublisherAddresses: []string{"203.0.113.9", "203.0.113.9", "198.51.100.4", "not-an-ip"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetAdded()) != 3 || len(resp.GetExisting()) != 1 || len(resp.GetSkipped()) != 1 {
		t.Fatalf("added=%d existing=%d skipped=%v", len(resp.GetAdded()), len(resp.GetExisting()), resp.GetSkipped())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// suspend --block also blocks every card fingerprint that verified the tenant,
// each once.
func TestAdminBlockTenantIdentifiersBlocksCardFingerprints(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	const tenant = "11111111-2222-3333-4444-555555555555"
	mock.ExpectBegin()
	mock.ExpectQuery("ListTenantBlockableIdentifiers").WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"entry_type", "value"}))
	mock.ExpectQuery("InsertBlocklistEntry").WithArgs("card_fingerprint", "fp_card1", "piracy", "op-user", nil, tenant, "abuse").
		WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "card_fingerprint", "fp_card1", "piracy", "op-user", time.Now(), nil, tenant, "abuse"))
	mock.ExpectExec("RecordBlocklistAudit").WithArgs(blockedEntryID, "card_fingerprint", "fp_card1", "added", "op-user", "piracy", nil, tenant, "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(tenant, "op-user", tenant, "tenant_identifiers_blocked", "piracy (1 added)").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOperatorAction(mock, "tenant", tenant, "tenant_identifiers_blocked", "piracy", "fp_card1")
	mock.ExpectCommit()
	resp, err := s.AdminBlockTenantIdentifiers(ctx, &commodorepb.AdminBlockTenantIdentifiersRequest{
		TenantId: tenant, Reason: "piracy", CardFingerprints: []string{"fp_card1", " fp_card1 ", ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetAdded()) != 1 || resp.GetAdded()[0].GetEntryType() != "card_fingerprint" {
		t.Fatalf("added = %v skipped = %v", resp.GetAdded(), resp.GetSkipped())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A wallet account cannot attach a blocked mailbox as its sign-in email.
func TestLinkEmailRefusesABlockedMailbox(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectEmailBlocked(mock, "email_domain", "throwaway.example")
	_, err := s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: "pirate@throwaway.example", Password: "new-password"})
	wantCode(t, err, codes.PermissionDenied)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Registration refuses throwaway mail domains, so linking one to a wallet
// account must not get around that.
func TestLinkEmailRefusesAThrowawayMailbox(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	_, err := s.LinkEmail(sessionContext(authSessionTestID), &commodorepb.LinkEmailRequest{Email: "Probe@MailDrop.cc", Password: "new-password"})
	wantCode(t, err, codes.InvalidArgument)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
