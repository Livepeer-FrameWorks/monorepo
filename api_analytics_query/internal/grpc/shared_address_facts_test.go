package grpc

import (
	"context"
	"net/netip"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	addressFactsTenant = "5eed0013-7a11-4e5e-8001-5eed00000001"
	addressFactsOtherA = "5eed0013-7a11-4e5e-8001-5eed0000000a"
	addressFactsOtherB = "5eed0013-7a11-4e5e-8001-5eed0000000b"
)

func addressFactsJWT(ctx context.Context, operator bool) context.Context {
	ctx = context.WithValue(context.WithValue(context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-1"), ctxkeys.KeyTenantID, addressFactsTenant)
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
}

func addressFactsServer(t *testing.T) (*PeriscopeServer, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("shared-address-facts-test")}, mock
}

// Both reads span every tenant, so a tenant cannot ask even about itself and
// never reaches ClickHouse.
func TestSharedAddressReadsAdmitOnlyOperators(t *testing.T) {
	server, _ := addressFactsServer(t)
	for name, ctx := range map[string]context.Context{"no auth": t.Context(), "tenant jwt": addressFactsJWT(t.Context(), false)} {
		if _, err := server.ListSharedAddressFacts(ctx, &commonpb.ListSharedTenantFactsRequest{TenantId: addressFactsTenant}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: facts = %v, want PermissionDenied", name, err)
		}
		if _, err := server.PreviewSignupNetworks(ctx, &periscopepb.PreviewSignupNetworksRequest{Networks: []string{"192.0.2.9"}}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: preview = %v, want PermissionDenied", name, err)
		}
	}
	operator := addressFactsJWT(t.Context(), true)
	for name, req := range map[string]*commonpb.ListSharedTenantFactsRequest{
		"no tenant": {}, "unknown kind": {TenantId: addressFactsTenant, Kinds: []string{"wallet"}},
		"value without kind": {TenantId: addressFactsTenant, Value: "192.0.2.9"}, "bad cursor": {TenantId: addressFactsTenant, AfterTenantId: "x"},
	} {
		if _, err := server.ListSharedAddressFacts(operator, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	for name, networks := range map[string][]string{"none": nil, "not a network": {"example.com"}} {
		if _, err := server.PreviewSignupNetworks(operator, &periscopepb.PreviewSignupNetworksRequest{Networks: networks}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestSharedAddressFactsKeepTheCountAndMarkACutPage(t *testing.T) {
	server, mock := addressFactsServer(t)
	columns := []string{"value", "others", "ids"}
	mock.ExpectQuery("ip_bucket").WithArgs(addressFactsTenant, addressFactsTenant, "00000000-0000-0000-0000-000000000000", 2, addressFactsTenant, "", "", 101).
		WillReturnRows(sqlmock.NewRows(columns).AddRow("192.0.2.0/24", uint64(900), addressFactsOtherA+","+addressFactsOtherB))
	mock.ExpectQuery("stream_start").WillReturnRows(sqlmock.NewRows(columns).AddRow("198.51.100.4", uint64(1), addressFactsOtherB))
	resp, err := server.ListSharedAddressFacts(addressFactsJWT(t.Context(), true), &commonpb.ListSharedTenantFactsRequest{TenantId: addressFactsTenant, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetFacts()) != 2 {
		t.Fatalf("facts = %+v, want one per kind", resp.GetFacts())
	}
	network, publisher := resp.GetFacts()[0], resp.GetFacts()[1]
	if network.GetOtherTenants() != 900 || len(network.GetTenantIds()) != 1 || !network.GetTenantIdsTruncated() {
		t.Errorf("sign-up network = %+v, want 900 tenants, one listed, marked cut", network)
	}
	if publisher.GetKind() != "publisher_address" || publisher.GetOtherTenants() != 1 || publisher.GetTenantIdsTruncated() {
		t.Errorf("publisher address = %+v", publisher)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSignupNetworkMatcherSeparatesCoveredFromPossible(t *testing.T) {
	match := signupNetworkMatcher([]netip.Prefix{
		netip.MustParsePrefix("192.0.2.9/32"), netip.MustParsePrefix("198.51.0.0/16"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32"),
	})
	for recorded, want := range map[string][2]bool{
		"192.0.2.0/24": {false, true}, "198.51.100.0/24": {true, false}, "203.0.113.0/24": {true, false},
		"203.0.114.0/24": {false, false}, "2001:db8:1::/48": {true, false}, "2001:db9::/48": {false, false},
	} {
		if covered, possible := match(netip.MustParsePrefix(recorded)); covered != want[0] || possible != want[1] {
			t.Errorf("%s: covered=%t possible=%t, want %v", recorded, covered, possible, want)
		}
	}
}

func TestPreviewSignupNetworksCountsPastTheListedPage(t *testing.T) {
	server, mock := addressFactsServer(t)
	mock.ExpectQuery("ip_bucket").WillReturnRows(sqlmock.NewRows([]string{"id", "prefix"}).
		AddRow(addressFactsTenant, "192.0.2.0/24").AddRow(addressFactsOtherA, "198.51.100.0/24").AddRow(addressFactsOtherB, "198.51.101.0/24"))
	resp, err := server.PreviewSignupNetworks(addressFactsJWT(t.Context(), true), &periscopepb.PreviewSignupNetworksRequest{Networks: []string{"198.51.0.0/16", "192.0.2.9"}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCoveredTenants() != 2 || len(resp.GetCoveredTenantIds()) != 1 || !resp.GetTenantIdsTruncated() || resp.GetPossibleTenants() != 1 || resp.GetRecordedTenants() != 3 {
		t.Fatalf("preview = %+v", resp)
	}
}
