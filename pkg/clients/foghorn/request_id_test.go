package foghorn

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

func TestCallsForwardTheRequestID(t *testing.T) {
	const id = "0d9f4c1e-6f0a-4f43-9d8b-1c5b2f1f7a10"
	var sent []string
	err := authInterceptor("token")(context.WithValue(t.Context(), ctxkeys.KeyRequestID, id), "/svc/Method", nil, nil, nil,
		func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			md, _ := metadata.FromOutgoingContext(ctx)
			sent = md.Get(grpcutil.RequestIDMetadataKey)
			return nil
		})
	if err != nil || len(sent) != 1 || sent[0] != id {
		t.Fatalf("sent request IDs %v, %v, want %s once", sent, err, id)
	}
}
