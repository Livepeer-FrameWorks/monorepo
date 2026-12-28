package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func expectSignupNetwork(mock sqlmock.Sqlmock, address, list string) {
	rows := sqlmock.NewRows([]string{"name"})
	if list != "" {
		rows.AddRow(list)
	}
	mock.ExpectQuery("FindSignupNetworkList").WithArgs(address).WillReturnRows(rows)
}

func clientAt(address string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-client-ip", address))
}

func TestRegisterRefusesAListedNetwork(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectEmailNotBlocked(mock)
	expectSignupsPaused(mock, "email", false)
	expectNoBlockedValues(mock, "signup_cidr")
	expectSignupNetwork(mock, "192.0.2.9", "shared-exits")
	resp, err := s.Register(clientAt("::ffff:192.0.2.9"), registerRequest("new@example.com"))
	if err != nil || resp.GetSuccess() || resp.GetMessage() != grpcutil.NetworkRefusedMessage {
		t.Fatalf("registration from a listed network = %+v, %v; want %q", resp, err, grpcutil.NetworkRefusedMessage)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNewWalletRefusedFromAListedNetwork(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
	expectSignupsPaused(mock, "wallet", false)
	expectNoBlockedValues(mock, "signup_cidr")
	expectSignupNetwork(mock, "2001:db8::5", "shared-exits")
	_, err := s.GetOrCreateWalletUser(clientAt("2001:db8::5"), &commodorepb.GetOrCreateWalletUserRequest{
		ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
	})
	if !grpcutil.IsNetworkRefused(err) {
		t.Fatalf("new wallet from a listed network = %v; want %q", err, grpcutil.NetworkRefusedMessage)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestExistingWalletSignsInFromAListedNetwork(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnRows(
		sqlmock.NewRows([]string{"tenant_id", "user_id"}).AddRow(hotPathTenant, "70000000-0000-4000-8000-0000000000c1"))
	mock.ExpectExec("UPDATE commodore.wallet_identities").WillReturnResult(sqlmock.NewResult(0, 1))
	resp, err := s.getOrCreateWalletUser(clientAt("192.0.2.9"), &commodorepb.GetOrCreateWalletUserRequest{
		ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr,
	})
	if err != nil || resp.GetTenantId() != hotPathTenant || resp.GetIsNew() {
		t.Fatalf("existing wallet = %+v, %v; want its own tenant without a network check", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSignupNetworkListUnreadableFailsClosed(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectNoBlockedValues(mock, "signup_cidr")
	mock.ExpectQuery("FindSignupNetworkList").WillReturnError(context.DeadlineExceeded)
	wantCode(t, s.refuseBlockedSignupAddress(context.Background(), "192.0.2.9"), codes.Unavailable)
}

func TestSignupNetworkCheckSkipsAnUnknownAddress(t *testing.T) {
	for _, address := range []string{"", "not-an-address"} {
		s, mock, done := newMockServer(t)
		if address != "" {
			expectNoBlockedValues(mock, "signup_cidr")
		}
		if err := s.refuseBlockedSignupAddress(context.Background(), address); err != nil {
			t.Errorf("address %q refused: %v", address, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		done()
	}
}

func TestNormalizeSignupNetworks(t *testing.T) {
	got, err := normalizeSignupNetworks([]string{"192.0.2.9", "::ffff:192.0.2.9", "198.51.100.7/24", "2001:db8::1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.9/32", "198.51.100.0/24", "2001:db8::1/128"}
	if len(got) != len(want) {
		t.Fatalf("networks = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("networks = %v, want %v", got, want)
		}
	}
	for name, bad := range map[string][]string{
		"empty": nil, "not an address": {"example.com"}, "all IPv4": {"0.0.0.0/0"}, "wide IPv4": {"10.0.0.0/8"},
		"all IPv6": {"::/0"}, "wide IPv6": {"2001::/16"}, "too many": make([]string, signupNetworkListMaxNetworks+1),
	} {
		if _, err := normalizeSignupNetworks(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestAdminSignupNetworkListsRequireOperatorAndExpiry(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	ctx := context.Background()
	valid := func() *commodorepb.AdminSetSignupNetworkListRequest {
		return &commodorepb.AdminSetSignupNetworkListRequest{Name: "shared-exits", Networks: []string{"192.0.2.9"}, Reason: "wave", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}
	}
	if _, err := s.AdminSetSignupNetworkList(ctx, valid()); err == nil {
		t.Error("set accepted without an operator")
	}
	if _, err := s.AdminListSignupNetworkLists(ctx, &commodorepb.AdminListSignupNetworkListsRequest{}); err == nil {
		t.Error("list accepted without an operator")
	}
	if _, err := s.AdminRemoveSignupNetworkList(ctx, &commodorepb.AdminRemoveSignupNetworkListRequest{Name: "shared-exits", Reason: "done"}); err == nil {
		t.Error("remove accepted without an operator")
	}
	for name, change := range map[string]func(*commodorepb.AdminSetSignupNetworkListRequest){
		"no expiry": func(r *commodorepb.AdminSetSignupNetworkListRequest) { r.ExpiresAt = nil },
		"past expiry": func(r *commodorepb.AdminSetSignupNetworkListRequest) {
			r.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
		},
		"long expiry": func(r *commodorepb.AdminSetSignupNetworkListRequest) {
			r.ExpiresAt = timestamppb.New(time.Now().Add(8 * 24 * time.Hour))
		},
		"no reason": func(r *commodorepb.AdminSetSignupNetworkListRequest) { r.Reason = " " },
		"bad name":  func(r *commodorepb.AdminSetSignupNetworkListRequest) { r.Name = "Shared Exits" },
	} {
		request := valid()
		change(request)
		if _, err := s.AdminSetSignupNetworkList(operatorJWTCtx(), request); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestAdminSetSignupNetworkListReplacesAndAudits(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expires := time.Now().Add(time.Hour).UTC()
	columns := []string{"id", "name", "network_count", "reason", "updated_by", "updated_at", "expires_at"}
	mock.ExpectBegin()
	mock.ExpectQuery("SetSignupNetworkList").WithArgs("shared-exits", `{"192.0.2.9/32"}`, "wave", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(blockedEntryID, "shared-exits", 1, "wave", "op", time.Now(), expires))
	mock.ExpectExec("INSERT INTO commodore.platform_blocklist_audit").
		WithArgs(blockedEntryID, signupNetworkListAuditType, "shared-exits (1 networks)", "updated", sqlmock.AnyArg(), "wave", sqlmock.AnyArg(), nil, "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectOperatorAction(mock, "signup_list", blockedEntryID, "signup_list_set", "wave", "192.0.2", "shared-exits")
	mock.ExpectCommit()
	resp, err := s.AdminSetSignupNetworkList(operatorJWTCtx(), &commodorepb.AdminSetSignupNetworkListRequest{
		Name: "shared-exits", Networks: []string{"192.0.2.9", "192.0.2.9/32"}, Reason: "wave", ExpiresAt: timestamppb.New(expires),
	})
	if err != nil || resp.GetList().GetNetworkCount() != 1 {
		t.Fatalf("set = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
