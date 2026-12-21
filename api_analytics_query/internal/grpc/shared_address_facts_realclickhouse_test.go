//go:build schema_verify

package grpc

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
)

// A tenant's sign-up network is its earliest recorded prefix only; later
// sign-ins elsewhere do not move it.
func TestSharedAddressFacts_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-shared-address-facts").SQL
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("shared-address-facts-test")}
	ctx := addressFactsJWT(t.Context(), true)
	now := time.Now().UTC().Truncate(time.Second)
	event := func(tenant, eventType, prefix string, at time.Time) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, `INSERT INTO periscope.api_events (event_id, tenant_id, event_type, source, resource_type, details, timestamp)
			VALUES (generateUUIDv4(), ?, ?, 'commodore', 'user', ?, ?)`, tenant, eventType, `{"ip_bucket":"`+prefix+`"}`, at); execErr != nil {
			t.Fatal(execErr)
		}
	}
	start := func(tenant, host string) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log (event_id, timestamp, tenant_id, stream_id, internal_name, node_id, event_type, event_data)
			VALUES (generateUUIDv4(), ?, ?, generateUUIDv4(), 'live-a', 'edge-a', 'stream_start', ?)`, now.Add(-time.Hour), tenant, `{"hostname":"`+host+`"}`); execErr != nil {
			t.Fatal(execErr)
		}
	}
	event(addressFactsTenant, "auth_registered", "192.0.2.0/24", now.Add(-3*time.Hour))
	event(addressFactsTenant, "auth_login_succeeded", "203.0.113.0/24", now.Add(-time.Hour))
	event(addressFactsOtherA, "wallet_linked", "192.0.2.0/24", now.Add(-2*time.Hour))
	event(addressFactsOtherB, "auth_login_succeeded", "203.0.113.0/24", now.Add(-2*time.Hour))
	event(addressFactsOtherB, "auth_login_failed", "192.0.2.0/24", now.Add(-4*time.Hour))
	start(addressFactsTenant, "198.51.100.4")
	start(addressFactsTenant, "198.51.100.5")
	start(addressFactsOtherA, "198.51.100.4")
	start(addressFactsOtherA, "198.51.100.4")
	start(addressFactsOtherB, "198.51.100.4")

	resp, err := server.ListSharedAddressFacts(ctx, &commonpb.ListSharedTenantFactsRequest{TenantId: addressFactsTenant})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetFacts()) != 2 ||
		resp.GetFacts()[0].GetValue() != "192.0.2.0/24" || !slices.Equal(resp.GetFacts()[0].GetTenantIds(), []string{addressFactsOtherA}) ||
		resp.GetFacts()[1].GetValue() != "198.51.100.4" || !slices.Equal(resp.GetFacts()[1].GetTenantIds(), []string{addressFactsOtherA, addressFactsOtherB}) {
		t.Fatalf("facts = %+v", resp.GetFacts())
	}
	page, err := server.ListSharedAddressFacts(ctx, &commonpb.ListSharedTenantFactsRequest{
		TenantId: addressFactsTenant, Kinds: []string{"publisher_address"}, Value: "198.51.100.4", AfterTenantId: addressFactsOtherA,
	})
	if err != nil || len(page.GetFacts()) != 1 || page.GetFacts()[0].GetOtherTenants() != 2 || !slices.Equal(page.GetFacts()[0].GetTenantIds(), []string{addressFactsOtherB}) {
		t.Fatalf("page = %+v, %v", page, err)
	}
	preview, err := server.PreviewSignupNetworks(ctx, &periscopepb.PreviewSignupNetworksRequest{Networks: []string{"192.0.2.9", "203.0.0.0/16"}})
	if err != nil || preview.GetCoveredTenants() != 1 || preview.GetPossibleTenants() != 2 || preview.GetRecordedTenants() != 3 {
		t.Fatalf("preview = %+v, %v; want one covered, two possible", preview, err)
	}
}
