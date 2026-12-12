package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/lookout"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type testPlatformIssueClient struct {
	lookout.PlatformIssueClient
	read func(context.Context) (*pb.PublishedPlatformIssues, error)
	save func(*pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error)
}

func (c testPlatformIssueClient) ReadPublishedPlatformIssues(ctx context.Context, _ *pb.ReadPublishedPlatformIssuesRequest) (*pb.PublishedPlatformIssues, error) {
	return c.read(ctx)
}

func (c testPlatformIssueClient) SavePlatformIssue(_ context.Context, req *pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error) {
	return c.save(req)
}

func TestPlatformIssuePublicFeedCacheAndCredentialBoundary(t *testing.T) {
	client := testPlatformIssueClient{}
	client.read = func(ctx context.Context) (*pb.PublishedPlatformIssues, error) {
		if ctxkeys.GetUserID(ctx) != "" || ctxkeys.GetTenantID(ctx) != "" || ctxkeys.GetJWTToken(ctx) != "" {
			t.Fatal("public request forwarded user identity")
		}
		return &pb.PublishedPlatformIssues{CheckedAt: timestamppb.Now()}, nil
	}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyUserID, "user")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant")
	ctx = context.WithValue(ctx, ctxkeys.KeyJWTToken, "jwt")
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/status/incidents?tenant=ignored", nil)
	run := func(client testPlatformIssueClient) *httptest.ResponseRecorder {
		router := gin.New()
		router.GET("/v1/status/incidents", PlatformIssueHandlers{Lookout: client}.PublicFeed)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, request)
		return out
	}
	out := run(client)
	if out.Code != http.StatusOK || !strings.Contains(out.Header().Get("Cache-Control"), "stale-if-error") ||
		!strings.Contains(out.Body.String(), `"open":[]`) {
		t.Fatalf("public feed = %d %q %s", out.Code, out.Header().Get("Cache-Control"), out.Body)
	}
	client.read = func(context.Context) (*pb.PublishedPlatformIssues, error) {
		return nil, status.Error(codes.Unavailable, "internal hostname")
	}
	out = run(client)
	if out.Code != http.StatusServiceUnavailable || out.Header().Get("Cache-Control") != "no-store" ||
		strings.Contains(out.Body.String(), "internal hostname") {
		t.Fatalf("public error = %d %q %s", out.Code, out.Header().Get("Cache-Control"), out.Body)
	}
}

func TestPlatformIssueAdminRequiresOperatorAndRejectsDemo(t *testing.T) {
	calls := 0
	client := testPlatformIssueClient{save: func(req *pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error) {
		calls++
		if !req.GetPublish() {
			t.Fatal("lost explicit publish")
		}
		return &pb.PlatformIssue{}, nil
	}}
	router := gin.New()
	router.POST("/issues", PlatformIssueHandlers{Lookout: client}.Save)
	jwt := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	jwt = context.WithValue(jwt, ctxkeys.KeyUserID, "actor")
	operator := context.WithValue(jwt, ctxkeys.KeyPlatformOperator, true)
	for _, test := range []struct {
		ctx  context.Context
		want int
	}{
		{context.Background(), http.StatusForbidden},
		{jwt, http.StatusForbidden},
		{context.WithValue(operator, ctxkeys.KeyDemoMode, true), http.StatusForbidden},
		{operator, http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(test.ctx, http.MethodPost, "/issues", strings.NewReader(`{"publish":true}`))
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != test.want || out.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("operator request = %d %q, want %d", out.Code, out.Body, test.want)
		}
	}
	if calls != 1 {
		t.Fatalf("Lookout calls = %d, want 1", calls)
	}
}
