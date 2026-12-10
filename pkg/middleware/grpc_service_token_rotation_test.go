package middleware

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestGRPCAuthInterceptorsAcceptTheServiceTokenRotationPeer(t *testing.T) {
	t.Setenv(auth.ServiceTokenEnv, "service-token")
	t.Setenv(auth.ServiceTokenAcceptedEnv, "rotation-peer")
	cfg := GRPCAuthConfig{ServiceToken: "service-token", MetadataPolicy: MetadataPolicyAllow}
	unary := GRPCAuthInterceptor(cfg)
	stream := GRPCStreamAuthInterceptor(cfg)
	for _, tc := range []struct {
		token string
		ok    bool
	}{{"service-token", true}, {"rotation-peer", true}, {"other-token", false}} {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.New(map[string]string{"authorization": "Bearer " + tc.token}))
		_, err := unary(ctx, struct{}{}, &grpc.UnaryServerInfo{FullMethod: "/svc/M"}, func(context.Context, any) (any, error) { return struct{}{}, nil })
		if (err == nil) != tc.ok {
			t.Fatalf("unary %s: err=%v, want accepted=%v", tc.token, err, tc.ok)
		}
		err = stream(nil, &rotationTestStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/svc/S"}, func(any, grpc.ServerStream) error { return nil })
		if (err == nil) != tc.ok {
			t.Fatalf("stream %s: err=%v, want accepted=%v", tc.token, err, tc.ok)
		}
	}
}

type rotationTestStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *rotationTestStream) Context() context.Context { return s.ctx }
