package middleware

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestGRPCLoggingNamesTheRequest(t *testing.T) {
	const id = "0d9f4c1e-6f0a-4f43-9d8b-1c5b2f1f7a10"
	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)
	_, err := GRPCLoggingInterceptor(logger)(context.WithValue(t.Context(), ctxkeys.KeyRequestID, id), nil,
		&grpc.UnaryServerInfo{FullMethod: "/svc/Method"}, func(context.Context, any) (any, error) {
			return nil, status.Error(codes.Internal, "pq: no such column")
		})
	if err == nil || !strings.Contains(logs.String(), `"request_id":"`+id+`"`) || !strings.Contains(logs.String(), "pq: no such column") {
		t.Fatalf("log does not link the request to its cause: %s", logs.String())
	}
}
