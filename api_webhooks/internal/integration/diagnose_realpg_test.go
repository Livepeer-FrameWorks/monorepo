//go:build schema_verify

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/consumer"
	"frameworks/api_webhooks/internal/grpcserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestWebhookDiagnosisTenantAndURLRedaction_RealPG(t *testing.T) {
	store := newStore(t, startPostgres(t))
	tenant, other := newTenant(), newTenant()
	endpoint := createEndpoint(t, store, tenant, "https://user:secret-password@hooks.example/hook/secret-path?token=secret-query#secret-fragment")
	createEndpoint(t, store, other, "https://other.example/hook")
	ctx := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	out, err := (&grpcserver.Server{Store: store}).DiagnoseWebhooks(ctx, &bosunpb.DiagnoseWebhooksRequest{TenantId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.GetEndpoints()) != 1 || out.GetEndpoints()[0].GetEndpoint().GetId() != endpoint.ID || out.GetEndpoints()[0].GetEndpoint().GetUrl() != "https://hooks.example" {
		t.Fatalf("wrong endpoint: %v", out)
	}
	body, err := protojson.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "secret-") || strings.Contains(string(body), "other.example") {
		t.Fatalf("diagnosis leaked URL credentials or another tenant: %s", body)
	}
}

func TestWebhookFleetDiagnosis_RealPG(t *testing.T) {
	db := startPostgres(t)
	store := newStore(t, db)
	server := &grpcserver.Server{Store: store}
	nonOperator := t.Context()
	request := &bosunpb.DiagnoseWebhookFleetRequest{WindowSeconds: 3600}
	if _, err := server.DiagnoseWebhookFleet(nonOperator, request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected operator gate, got %v", err)
	}
	ctx := context.WithValue(context.WithValue(context.WithValue(nonOperator, ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	first, second := newTenant(), newTenant()
	retry := createEndpoint(t, store, first, "https://retry.example/hook")
	failed := createEndpoint(t, store, first, "https://failed.example/hook")
	passed := createEndpoint(t, store, second, "https://passed.example/hook")
	stale := createEndpoint(t, store, second, "https://stale.example/hook")
	createEndpoint(t, store, second, "https://fresh.example/hook")
	backdateEndpoints(t, db)
	handler := &consumer.Handler{Recorder: store}
	for _, tenant := range []string{first, second} {
		_, record := streamLiveRecord(t, tenant, topology.TopicDomainEvents)
		if err := handler.Handle(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `UPDATE bosun.webhook_deliveries SET attempts = 2, status = 'pending',
        created_at = $1, last_replayed_at = $2 WHERE endpoint_id = $3`, now.Add(-48*time.Hour), now.Add(-10*time.Minute), retry.ID); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		id, state string
		age       time.Duration
	}{{failed.ID, "failed", 5 * time.Minute}, {passed.ID, "succeeded", 5 * time.Minute}, {stale.ID, "failed", 2 * time.Hour}} {
		if _, err := db.ExecContext(ctx, `UPDATE bosun.webhook_deliveries SET status = $1, attempts = 2,
            finished_at = $2 WHERE endpoint_id = $3`, fixture.state, now.Add(-fixture.age), fixture.id); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := server.DiagnoseWebhookFleet(ctx, request)
	if err != nil || stats.GetPendingRetries() != 1 || stats.GetDeliveriesFailed() != 1 || stats.GetDeliveriesSucceeded() != 1 ||
		stats.GetOldestRetrySeconds() < 600 || stats.GetOldestRetrySeconds() > 610 {
		t.Fatalf("fleet stats = %v, %v", stats, err)
	}
}
