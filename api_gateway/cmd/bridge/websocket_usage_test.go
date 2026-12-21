package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_gateway/graph"
	"frameworks/api_gateway/graph/generated"
	"frameworks/api_gateway/internal/middleware"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/gin-gonic/gin"
)

type usageSink struct {
	decklog.Interface
	mu     sync.Mutex
	events []*ipcpb.ServiceEvent
}

func (s *usageSink) SendServiceEvent(event *ipcpb.ServiceEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *usageSink) SendServiceEventContext(_ context.Context, event *ipcpb.ServiceEvent) error {
	return s.SendServiceEvent(event)
}

// A WebSocket operation carries no gin context and never passes the HTTP
// usage middleware, so it is counted when its response is written. An HTTP
// operation is counted by that middleware only.
func TestWebsocketOperationsCountAsAPIRequests(t *testing.T) {
	const tenant = "5eed0005-7a11-4e5e-8001-5eed0000000a"
	for name, tc := range map[string]struct {
		http           bool
		query          string
		requests, errs uint32
	}{
		"websocket query":            {false, `query Version { serverInfo { version } }`, 1, 0},
		"websocket operation failed": {false, `mutation Create { createStream(input: {name: "x"}) { __typename } }`, 1, 1},
		"http query":                 {true, `query Version { serverInfo { version } }`, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			sink := &usageSink{}
			tracker := middleware.NewUsageTracker(middleware.UsageTrackerConfig{Decklog: sink, FlushInterval: time.Hour, ServiceTenantID: tenant})
			srv := handler.New(generated.NewExecutableSchema(generated.Config{Resolvers: &graph.Resolver{}}))
			srv.AddTransport(transport.POST{})
			srv.SetRecoverFunc(func(context.Context, any) error { return http.ErrAbortHandler })
			srv.AroundResponses(observeGraphQLResponse(tracker))
			ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, tenant)
			ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "wallet")
			if tc.http {
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx = context.WithValue(ctx, ctxkeys.KeyGinContext, ginCtx)
			}
			body := strings.NewReader(`{"query": "` + strings.ReplaceAll(tc.query, `"`, `\"`) + `"}`)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", body)
			req.Header.Set("Content-Type", "application/json")
			srv.ServeHTTP(httptest.NewRecorder(), req)
			tracker.Stop()

			var requests, errs uint32
			for _, event := range sink.events {
				for _, agg := range event.GetApiRequestBatch().GetAggregates() {
					if agg.GetTenantId() != tenant || agg.GetAuthType() != "wallet" || len(agg.GetRootFields()) != 1 || agg.GetOperationName() == "" {
						t.Errorf("aggregate = %v", agg)
					}
					requests += agg.GetRequestCount()
					errs += agg.GetErrorCount()
				}
			}
			if requests != tc.requests || errs != tc.errs {
				t.Fatalf("counted %d requests with %d errors, want %d with %d", requests, errs, tc.requests, tc.errs)
			}
		})
	}
}
