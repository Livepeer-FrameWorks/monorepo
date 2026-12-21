package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"
)

type refusingCommodore struct {
	commodorepb.UnimplementedPushTargetServiceServer
	commodorepb.UnimplementedStreamServiceServer
	err   atomic.Pointer[error]
	calls atomic.Int32
}

func (f *refusingCommodore) answer(err error) { f.err.Store(&err) }

func (f *refusingCommodore) result() error {
	f.calls.Add(1)
	if err := f.err.Load(); err != nil {
		return *err
	}
	return nil
}

func (f *refusingCommodore) CreatePushTarget(context.Context, *commodorepb.CreatePushTargetRequest) (*commodorepb.PushTarget, error) {
	return &commodorepb.PushTarget{Id: "pt"}, f.result()
}

func (f *refusingCommodore) CreateStream(context.Context, *commodorepb.CreateStreamRequest) (*commodorepb.CreateStreamResponse, error) {
	return nil, f.result()
}

// refusalHarness serves the real GraphQL schema behind the HTTP access
// middleware, with Commodore reached over gRPC. The user is taken from the
// X-Test-User header; without it the caller is anonymous.
func refusalHarness(t *testing.T) (*refusingCommodore, func(user, query string) *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	backend := &refusingCommodore{}
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	commodorepb.RegisterPushTargetServiceServer(grpcServer, backend)
	commodorepb.RegisterStreamServiceServer(grpcServer, backend)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)
	client, err := commodore.NewGRPCClient(commodore.GRPCConfig{GRPCAddr: lis.Addr().String(), AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	services := fakeServiceClients()
	services.Commodore = client
	limiter := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logging.NewLogger()})
	t.Cleanup(limiter.Stop)
	graphqlServer, ok := newRealPathTestServer(services).handler.(*handler.Server)
	if !ok {
		t.Fatal("unexpected GraphQL handler type")
	}
	graphqlServer.SetErrorPresenter(gatewayerrors.ErrorPresenter(logging.NewLogger()))
	graphqlServer.AroundOperations(middleware.GraphQLRefusalScope())
	graphqlServer.AroundFields(middleware.GraphQLFieldRefusals(limiter))

	router := gin.New()
	router.Use(func(c *gin.Context) {
		if user := c.GetHeader("X-Test-User"); user != "" {
			ctx := context.WithValue(realPathContext(c.Request.Context()), ctxkeys.KeyUserID, user)
			c.Set(string(ctxkeys.KeyTenantID), "tenant-realpath-1")
			c.Request = c.Request.WithContext(ctx)
		} else {
			c.Set(string(ctxkeys.KeyPublicAllowlisted), true)
		}
	})
	unlimited := func(string) (int, int) { return 100000, 100000 }
	router.POST("/graphql", middleware.RateLimitMiddlewareWithX402(limiter, unlimited, nil, nil, nil, nil, nil), gin.WrapH(graphqlServer))
	return backend, func(user, query string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"query": query})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
}

const (
	createTargetField = `createPushTarget(streamId: "11111111-1111-4111-8111-111111111111", input: {name: "n", targetUri: "rtmp://live.example.com/app/key"}) { id }`
	createTarget      = `mutation { ` + createTargetField + ` }`
	createTypedStream = `mutation { createStream(input: {name: "n"}) { __typename ... on ValidationError { message } } }`
	repeats           = 80
)

func countThrottled(t *testing.T, send func(user, query string) *httptest.ResponseRecorder, user, query string) (throttled int) {
	t.Helper()
	for range repeats {
		w := send(user, query)
		switch w.Code {
		case http.StatusOK:
		case http.StatusTooManyRequests:
			throttled++
			if seconds, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || seconds < 1 {
				t.Fatalf("429 with Retry-After %q", w.Header().Get("Retry-After"))
			}
			if !strings.Contains(w.Body.String(), `"code":"RATE_LIMITED"`) {
				t.Fatalf("429 body = %s", w.Body)
			}
		default:
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
	}
	return throttled
}

func TestRepeatedlyRefusedCallerIsSlowed(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		err         error
	}{
		{"validation", createTarget, status.Error(codes.InvalidArgument, "invalid target_uri")},
		{"authorization", createTarget, status.Error(codes.PermissionDenied, "not allowed")},
		{"typed_error_with_http_200", createTypedStream, status.Error(codes.InvalidArgument, "invalid title")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, send := refusalHarness(t)
			backend.answer(tc.err)
			if throttled := countThrottled(t, send, "prober", tc.query); throttled == 0 {
				t.Fatalf("%d refused requests were all served", repeats)
			}
			if calls := backend.calls.Load(); calls >= repeats {
				t.Fatalf("Commodore received %d calls", calls)
			}
			backend.answer(nil)
			if w := send("colleague", createTarget); w.Code != http.StatusOK {
				t.Fatalf("another user of the account got %d", w.Code)
			}
		})
	}
}

func TestOrdinaryCallersAreNotSlowed(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Internal, codes.Unavailable, codes.DeadlineExceeded, codes.Unknown,
		codes.NotFound, codes.AlreadyExists, codes.FailedPrecondition, codes.ResourceExhausted,
	} {
		t.Run(code.String(), func(t *testing.T) {
			backend, send := refusalHarness(t)
			backend.answer(status.Error(code, "answer"))
			for _, query := range []string{createTarget, createTypedStream} {
				if throttled := countThrottled(t, send, "customer", query); throttled != 0 {
					t.Fatalf("%d requests slowed after %s answers", throttled, code)
				}
			}
		})
	}
	t.Run("occasional_mistakes", func(t *testing.T) {
		backend, send := refusalHarness(t)
		for i := range 200 {
			backend.answer(nil)
			if i%20 == 0 {
				backend.answer(status.Error(codes.InvalidArgument, "typo"))
			}
			if w := send("customer", createTarget); w.Code != http.StatusOK {
				t.Fatalf("request %d got %d", i, w.Code)
			}
		}
	})
}

func TestBatchedMutationsDoNotAvoidTheSlowdown(t *testing.T) {
	backend, send := refusalHarness(t)
	backend.answer(status.Error(codes.InvalidArgument, "invalid target_uri"))
	var document strings.Builder
	document.WriteString("mutation {")
	for i := range repeats {
		fmt.Fprintf(&document, " a%d: %s", i, createTargetField)
	}
	document.WriteString(" }")
	if w := send("prober", document.String()); !strings.Contains(w.Body.String(), "RATE_LIMITED") {
		t.Fatalf("a document with %d refused mutations ran in full", repeats)
	}
	if calls := backend.calls.Load(); calls >= repeats {
		t.Fatalf("Commodore received %d calls from one document", calls)
	}
}

func TestResourceLimitIsPresentedToGraphQLClients(t *testing.T) {
	backend, send := refusalHarness(t)
	for _, tc := range []struct {
		query    string
		resource grpcutil.LimitedResource
	}{{createTarget, grpcutil.LimitedStreamRestreamTargets}, {createTypedStream, grpcutil.LimitedStreams}} {
		backend.answer(grpcutil.ResourceLimitError(tc.resource, 20))
		body := send("customer", tc.query).Body.String()
		for _, want := range []string{`"code":"RESOURCE_LIMIT_REACHED"`, `"limit":20`, `"resource":"` + string(tc.resource) + `"`, "limit of 20"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s response misses %s: %s", tc.resource, want, body)
			}
		}
	}
}
