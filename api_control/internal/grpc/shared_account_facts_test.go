package grpc

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	factsTenant = "5eed0011-0000-4000-8000-000000000001"
	factsOtherA = "5eed0011-0000-4000-8000-00000000000a"
	factsOtherB = "5eed0011-0000-4000-8000-00000000000b"
	nilTenant   = "00000000-0000-0000-0000-000000000000"
)

var sharedFactColumns = []string{"value", "other_tenants", "tenant_ids"}

func TestSharedAccountFactsRefuseNonOperatorsAndBadInput(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	valid := &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant}
	for name, ctx := range map[string]context.Context{"no auth": context.Background(), "the tenant itself": ctxAs("user-1", factsTenant, "owner")} {
		if _, err := s.AdminListSharedAccountFacts(ctx, valid); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: facts = %v, want a refusal", name, err)
		}
		if _, err := s.AdminPreviewAccountBlock(ctx, &commodorepb.AdminPreviewAccountBlockRequest{EntryType: "email_domain", Value: "example.com"}); err == nil || status.Code(err) == codes.Internal {
			t.Errorf("%s: preview = %v, want a refusal", name, err)
		}
	}
	for name, req := range map[string]*commonpb.ListSharedTenantFactsRequest{
		"no tenant":          {},
		"unknown kind":       {TenantId: factsTenant, Kinds: []string{"publisher_address"}},
		"value without kind": {TenantId: factsTenant, Value: "example.com"},
		"bad cursor":         {TenantId: factsTenant, AfterTenantId: "x"},
	} {
		if _, err := s.AdminListSharedAccountFacts(operatorJWTCtx(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

// Each fact names every other tenant's count, and a page of tenant IDs marked
// as cut when more follow.
func TestSharedMailFactsCountEveryTenantAndMarkACutPage(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("ListTenantMailboxes").WithArgs(factsTenant, 101).
		WillReturnRows(sqlmock.NewRows([]string{"mailbox", "domain"}).AddRow("a@example.com", "example.com").AddRow("b@example.com", "example.com"))
	mock.ExpectQuery("ListTenantsSharingMailboxes").WithArgs(nilTenant, 2, pq.Array([]string{"a@example.com", "b@example.com"}), factsTenant).
		WillReturnRows(sqlmock.NewRows(sharedFactColumns))
	mock.ExpectQuery("ListTenantsSharingMailDomains").WithArgs(nilTenant, 2, pq.Array([]string{"example.com"}), factsTenant).
		WillReturnRows(sqlmock.NewRows(sharedFactColumns).AddRow("example.com", 4100, pq.Array([]string{factsOtherA, factsOtherB})))
	resp, err := s.AdminListSharedAccountFacts(operatorJWTCtx(), &commonpb.ListSharedTenantFactsRequest{
		TenantId: factsTenant, Kinds: []string{factMailbox, factMailDomain}, Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetFacts()) != 1 {
		t.Fatalf("facts = %+v, want only the shared domain", resp.GetFacts())
	}
	fact := resp.GetFacts()[0]
	if fact.GetKind() != factMailDomain || fact.GetOtherTenants() != 4100 || len(fact.GetTenantIds()) != 1 || !fact.GetTenantIdsTruncated() {
		t.Fatalf("fact = %+v, want 4100 tenants with one listed and the page marked cut", fact)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Destination URIs are encrypted; only their hosts are compared and returned.
func TestSharedRestreamHostsNeverReturnThePathOrKey(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	encryptor, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	otherKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "pull-source-uri")
	if err != nil {
		t.Fatal(err)
	}
	unreadable, err := otherKeys.Encrypt("rtmp://relay.example/app/secret-key")
	if err != nil {
		t.Fatal(err)
	}
	s.fieldEncryptor = encryptor
	seal := func(uri string) string {
		t.Helper()
		sealed, sealErr := encryptor.Encrypt(uri)
		if sealErr != nil {
			t.Fatal(sealErr)
		}
		return sealed
	}
	inventory := []string{"id", "stream_id", "platform", "target_uri", "is_enabled", "status", "created_at", "last_pushed_at"}
	mock.ExpectQuery("ListTenantPushTargetsForInventory").WithArgs(factsTenant, 1001).WillReturnRows(sqlmock.NewRows(inventory).
		AddRow("t1", "s1", "custom", seal("rtmp://User:pw@Relay.example:1935/app/own-secret-key"), true, "idle", nil, nil))
	page := sqlmock.NewRows([]string{"id", "tenant_id", "target_uri"})
	for i, row := range [][2]string{
		{factsTenant, "rtmp://relay.example/app/own-secret-key"},
		{factsOtherB, "rtmps://relay.example/app/other-secret-key"},
		{factsOtherA, "rtmp://relay.example/live/third-secret-key"},
		{factsOtherA, "rtmp://relay.example/live/fourth-secret-key"},
		{factsOtherB, "rtmp://elsewhere.example/app/secret-key"},
	} {
		page.AddRow("5eed0011-0000-4000-9000-00000000000"+string(rune('1'+i)), row[0], seal(row[1]))
	}
	page.AddRow("5eed0011-0000-4000-9000-000000000009", factsOtherB, unreadable)
	mock.ExpectQuery("ListPushTargetHostPage").WithArgs(nilTenant, 1000).WillReturnRows(page)
	resp, err := s.AdminListSharedAccountFacts(operatorJWTCtx(), &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant, Kinds: []string{factRestreamHost}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetFacts()) != 1 || resp.GetFacts()[0].GetValue() != "relay.example" || resp.GetFacts()[0].GetOtherTenants() != 2 {
		t.Fatalf("facts = %+v, want relay.example shared by two other tenants", resp.GetFacts())
	}
	if ids := resp.GetFacts()[0].GetTenantIds(); len(ids) != 2 || ids[0] != factsOtherA || ids[1] != factsOtherB {
		t.Fatalf("tenant ids = %v, want the two others in order", ids)
	}
	if resp.GetUnreadableValues() != 1 {
		t.Fatalf("unreadable values = %d, want the undecryptable one counted", resp.GetUnreadableValues())
	}
	if printed := protojson.Format(resp); strings.Contains(printed, "secret") || strings.Contains(printed, "pw") {
		t.Fatalf("the answer carries part of a destination URI: %s", printed)
	}
}

func TestSharedFactReadFailureIsNotAnEmptyAnswer(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("ListTenantSignInAddresses").WillReturnRows(sqlmock.NewRows([]string{"address"}).AddRow("192.0.2.9"))
	mock.ExpectQuery("ListTenantsSharingSignInAddresses").WillReturnError(context.DeadlineExceeded)
	if resp, err := s.AdminListSharedAccountFacts(operatorJWTCtx(), &commonpb.ListSharedTenantFactsRequest{TenantId: factsTenant, Kinds: []string{factSignInAddress}}); err == nil {
		t.Fatalf("facts = %+v, want an error", resp)
	}
}

func TestAdminPreviewAccountBlockNormalizesCountsAndPages(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("PreviewEmailDomainBlock").WithArgs(nilTenant, 2, "example.com").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_count", "tenant_ids"}).AddRow(7, pq.Array([]string{factsOtherA, factsOtherB})))
	resp, err := s.AdminPreviewAccountBlock(operatorJWTCtx(), &commodorepb.AdminPreviewAccountBlockRequest{EntryType: "email_domain", Value: " Example.com ", Limit: 1})
	if err != nil || resp.GetTenantCount() != 7 || len(resp.GetTenantIds()) != 1 || !resp.GetHasMore() || resp.GetValue() != "example.com" {
		t.Fatalf("preview = %+v, %v", resp, err)
	}
	if _, err := s.AdminPreviewAccountBlock(operatorJWTCtx(), &commodorepb.AdminPreviewAccountBlockRequest{EntryType: "target_host", Value: "relay.example"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a type without account matches = %v, want InvalidArgument", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
