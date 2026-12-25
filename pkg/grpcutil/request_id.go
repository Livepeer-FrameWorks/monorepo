package grpcutil

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

// RequestIDMetadataKey carries the server-made request ID between services, so
// the log line of the service that failed names the same request as the answer.
const RequestIDMetadataKey = "x-request-id"

// WithOutgoingRequestID adds the request ID of ctx to the outgoing metadata.
func WithOutgoingRequestID(ctx context.Context) context.Context {
	id := ctxkeys.GetRequestID(ctx)
	if id == "" {
		return ctx
	}
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.MD{}
	}
	md.Set(RequestIDMetadataKey, id)
	return metadata.NewOutgoingContext(ctx, md)
}

// requestIDUnaryServerInterceptor puts the caller's request ID in the handler's
// context. A value that is not a canonical UUID was not made by
// middleware.RequestIDMiddleware and is dropped.
func requestIDUnaryServerInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if values := metadata.ValueFromIncomingContext(ctx, RequestIDMetadataKey); len(values) == 1 {
		if parsed, err := uuid.Parse(values[0]); err == nil && parsed.String() == values[0] {
			ctx = context.WithValue(ctx, ctxkeys.KeyRequestID, values[0])
		}
	}
	return handler(ctx, req)
}
