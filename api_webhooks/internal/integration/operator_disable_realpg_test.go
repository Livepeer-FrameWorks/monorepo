//go:build schema_verify

package integration

import (
	"context"
	"testing"

	"frameworks/api_webhooks/internal/consumer"
	"frameworks/api_webhooks/internal/grpcserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOperatorDisablesTenantWebhookEndpoint_RealPG(t *testing.T) {
	db := startPostgres(t)
	store := newStore(t, db)
	tenant, other := newTenant(), newTenant()
	endpoint := createEndpoint(t, store, tenant, "https://contained.example/hook")
	bystander := createEndpoint(t, store, other, "https://bystander.example/hook")
	backdateEndpoints(t, db)
	handler := &consumer.Handler{Recorder: store}
	for _, id := range []string{tenant, other} {
		_, record := streamLiveRecord(t, id, topology.TopicDomainEvents)
		if err := handler.Handle(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	server := &grpcserver.Server{Store: store}
	ctx := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	disable := func(tenantID, endpointID string) (*bosunpb.AdminDisableTenantWebhookEndpointResponse, error) {
		return server.AdminDisableTenantWebhookEndpoint(ctx, &bosunpb.AdminDisableTenantWebhookEndpointRequest{TenantId: tenantID, EndpointId: endpointID, Reason: "abuse"})
	}
	if _, err := disable(tenant, bystander.ID); status.Code(err) != codes.NotFound {
		t.Fatalf("endpoint of another tenant: %v, want NotFound", err)
	}
	for _, want := range []struct {
		changed bool
		skipped int32
	}{{true, 1}, {false, 0}} {
		got, err := disable(tenant, endpoint.ID)
		if err != nil || got.GetChanged() != want.changed || got.GetSkippedDeliveries() != want.skipped {
			t.Fatalf("disable = %v, %v; want %+v", got, err, want)
		}
	}
	// A delivery left pending for a disabled endpoint is withdrawn by a rerun.
	if _, err := db.ExecContext(ctx, `UPDATE bosun.webhook_deliveries SET status = 'pending', finished_at = NULL WHERE endpoint_id = $1`, endpoint.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := disable(tenant, endpoint.ID); err != nil || !got.GetChanged() || got.GetSkippedDeliveries() != 1 {
		t.Fatalf("rerun with a pending delivery = %v, %v", got, err)
	}
	for id, want := range map[string]struct {
		status  bosunpb.WebhookEndpointStatus
		pending int32
		history int
	}{tenant: {bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_DISABLED, 0, 2}, other: {bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED, 1, 0}} {
		out, err := server.DiagnoseWebhooks(ctx, &bosunpb.DiagnoseWebhooksRequest{TenantId: id})
		if err != nil {
			t.Fatal(err)
		}
		item := out.GetEndpoints()[0]
		if item.GetEndpoint().GetStatus() != want.status || item.GetPendingDeliveries() != want.pending || len(out.GetOperatorHistory()) != want.history {
			t.Fatalf("diagnosis = %v, want %+v", out, want)
		}
	}
}
