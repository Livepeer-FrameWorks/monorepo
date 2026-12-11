package purser

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"google.golang.org/grpc"
)

type hangingWebhookPurser struct {
	purserpb.UnimplementedWebhookServiceServer
	purserpb.UnimplementedBillingServiceServer
}

func (hangingWebhookPurser) ProcessWebhook(ctx context.Context, _ *sharedpb.WebhookRequest) (*sharedpb.WebhookResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (hangingWebhookPurser) GetTenantAdmissionStatus(_ context.Context, _ *purserpb.GetTenantAdmissionStatusRequest) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return &purserpb.GetTenantAdmissionStatusResponse{BillingModel: "postpaid"}, nil
}

// Webhook forwarding that times out must not open the breaker the gateway's
// billing checks use on the same Purser connection.
func TestWebhookTimeoutsDoNotOpenTheBillingBreaker(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	purserpb.RegisterWebhookServiceServer(server, hangingWebhookPurser{})
	purserpb.RegisterBillingServiceServer(server, hangingWebhookPurser{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client, err := NewGRPCClient(GRPCConfig{GRPCAddr: listener.Addr().String(), ServiceToken: "service-token", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	for range 20 {
		ctx, cancel := context.WithTimeout(clients.WithSingleAttempt(context.Background()), 20*time.Millisecond)
		_, _ = client.ProcessWebhook(ctx, &sharedpb.WebhookRequest{Provider: "stripe"})
		cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.GetTenantAdmissionStatus(ctx, "tenant-1"); err != nil {
		t.Fatalf("billing check after webhook timeouts: %v", err)
	}
}
