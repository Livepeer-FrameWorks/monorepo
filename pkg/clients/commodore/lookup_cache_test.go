package commodore

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// ownerLookupStub answers like Commodore: the service token finds every
// object, a session finds only the objects of tenant-a.
type ownerLookupStub struct {
	commodorepb.UnimplementedInternalServiceServer
}

func finds(ctx context.Context) bool {
	md, _ := metadata.FromIncomingContext(ctx)
	bearer := md.Get("authorization")
	return len(bearer) == 1 && (bearer[0] == "Bearer service-token" || bearer[0] == "Bearer session-tenant-a")
}

func (ownerLookupStub) ResolveClipHash(ctx context.Context, _ *commodorepb.ResolveClipHashRequest) (*commodorepb.ResolveClipHashResponse, error) {
	return &commodorepb.ResolveClipHashResponse{Found: finds(ctx)}, nil
}

func (ownerLookupStub) ResolveDVRHash(ctx context.Context, _ *commodorepb.ResolveDVRHashRequest) (*commodorepb.ResolveDVRHashResponse, error) {
	return &commodorepb.ResolveDVRHashResponse{Found: finds(ctx)}, nil
}

func (ownerLookupStub) ResolveVodHash(ctx context.Context, _ *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
	return &commodorepb.ResolveVodHashResponse{Found: finds(ctx)}, nil
}

func (ownerLookupStub) ResolveIdentifier(ctx context.Context, _ *commodorepb.ResolveIdentifierRequest) (*commodorepb.ResolveIdentifierResponse, error) {
	return &commodorepb.ResolveIdentifierResponse{Found: finds(ctx)}, nil
}

func TestLookupCacheKeepsCallersApart(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	commodorepb.RegisterInternalServiceServer(server, ownerLookupStub{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewGRPCClient(GRPCConfig{
		GRPCAddr: listener.Addr().String(), Logger: logging.NewLogger(), ServiceToken: "service-token", AllowInsecure: true,
		Cache: cache.New(cache.Options{TTL: time.Hour, StaleWhileRevalidate: time.Hour, NegativeTTL: time.Minute, MaxEntries: 100}, cache.MetricsHooks{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	session := func(tenantID string) context.Context {
		ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, tenantID)
		ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
		return context.WithValue(ctx, ctxkeys.KeyJWTToken, "session-"+tenantID)
	}
	lookups := map[string]func(context.Context) (bool, error){
		"clip": func(ctx context.Context) (bool, error) {
			resp, err := client.ResolveClipHash(ctx, "h")
			return resp.GetFound(), err
		},
		"dvr": func(ctx context.Context) (bool, error) {
			resp, err := client.ResolveDVRHash(ctx, "h")
			return resp.GetFound(), err
		},
		"vod": func(ctx context.Context) (bool, error) {
			resp, err := client.ResolveVodHash(ctx, "h")
			return resp.GetFound(), err
		},
		"identifier": func(ctx context.Context) (bool, error) {
			resp, err := client.ResolveIdentifier(ctx, "h")
			return resp.GetFound(), err
		},
	}
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			for _, call := range []struct {
				caller string
				ctx    context.Context
				want   bool
			}{
				{"service", t.Context(), true},
				{"service acting for tenant-b", context.WithValue(t.Context(), ctxkeys.KeyTenantID, "tenant-b"), true},
				{"owner session", session("tenant-a"), true},
				{"other session", session("tenant-b"), false},
				{"service again", t.Context(), true},
			} {
				found, err := lookup(call.ctx)
				if err != nil {
					t.Fatalf("%s: %v", call.caller, err)
				}
				if found != call.want {
					t.Errorf("%s: found = %v, want %v", call.caller, found, call.want)
				}
			}
		})
	}
}
