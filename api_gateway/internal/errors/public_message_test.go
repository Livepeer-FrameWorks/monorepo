package errors

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestPublicMessageKeepsOnlyTextWrittenForTheCaller(t *testing.T) {
	dial := &url.Error{Op: "Post", URL: "http://purser.internal:9003/rpc", Err: errors.New("dial tcp 10.0.0.7:9003: connection refused")}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"field problem":            {status.Error(codes.InvalidArgument, "title is too long"), "title is too long"},
		"wrapped field problem":    {fmt.Errorf("failed to create stream: %w", status.Error(codes.InvalidArgument, "title is too long")), "failed to create stream: title is too long"},
		"limit":                    {status.Error(codes.ResourceExhausted, "retry in 30 seconds"), "retry in 30 seconds"},
		"response over size limit": {status.Error(codes.ResourceExhausted, "grpc: received message larger than max (9 vs. 4)"), "internal error"},
		"missing permission":       {status.Error(codes.PermissionDenied, "tenant 7 has no role on cluster x"), "permission denied"},
		"service failure":          {fmt.Errorf("failed to list: %w", status.Error(codes.Internal, "pq: no such column")), "failed to list: internal error"},
		"network failure":          {fmt.Errorf("failed to reach the service: %w", dial), "failed to reach the service"},
		"bare network failure":     {dial, "internal error"},
		"deadline":                 {fmt.Errorf("query failed: %w", context.DeadlineExceeded), "query failed"},
		"own refusal":              {middleware.InvalidInput("stream_id is required"), "stream_id is required"},
		"joined":                   {errors.Join(errors.New("first"), dial), "first"},
		"explicit":                 {WithPublicMessage("Skipper is unavailable", dial), "Skipper is unavailable"},
		"nil":                      {nil, "request failed"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := PublicMessage(tc.err); got != tc.want {
				t.Fatalf("PublicMessage = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReportLinksTheAnswerToItsLogLine(t *testing.T) {
	const id = "3b1f0a52-6f0e-4a53-8d1e-0c6d5e4f3a2b"
	ctx := context.WithValue(t.Context(), ctxkeys.KeyRequestID, id)
	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)

	if got := Report(ctx, logger, status.Error(codes.Internal, "pq: no such column"), "Failed to list nodes"); got != "Failed to list nodes: internal error (reference: "+id+")" {
		t.Fatalf("platform fault answer = %q", got)
	}
	if !strings.Contains(logs.String(), id) || !strings.Contains(logs.String(), "pq: no such column") {
		t.Fatalf("log does not link the reference to the cause: %s", logs.String())
	}
	if got := Report(ctx, logger, status.Error(codes.InvalidArgument, "name is required"), "Failed to list nodes"); got != "Failed to list nodes: name is required" {
		t.Fatalf("caller's fault answer = %q", got)
	}
}

func TestPresenterReferencesPlatformFaultsOnly(t *testing.T) {
	const id = "3b1f0a52-6f0e-4a53-8d1e-0c6d5e4f3a2b"
	ctx := context.WithValue(t.Context(), ctxkeys.KeyRequestID, id)
	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)
	present := ErrorPresenter(logger)

	failed := present(ctx, status.Error(codes.Internal, "pq: no such column"))
	if failed.Extensions["request_id"] != id || !strings.Contains(logs.String(), id) {
		t.Fatalf("platform fault = %+v, log %s", failed, logs.String())
	}
	leaked := present(ctx, fmt.Errorf("failed to query: %w", &url.Error{Op: "Get", URL: "http://purser.internal", Err: errors.New("refused")}))
	if leaked.Message != "failed to query" || leaked.Extensions["request_id"] != id {
		t.Fatalf("network failure = %+v", leaked)
	}
	if refused := present(ctx, middleware.InvalidInput("name is required")); refused.Extensions["request_id"] != nil || refused.Message != "name is required" {
		t.Fatalf("caller's fault = %+v", refused)
	}
}
