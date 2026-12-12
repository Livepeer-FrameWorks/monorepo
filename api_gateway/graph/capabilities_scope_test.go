package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"frameworks/api_gateway/graph/generated"
	"frameworks/api_gateway/internal/clients/clientstest"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/resolvers"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
)

type capabilitiesResponse struct {
	Data *struct {
		Capabilities *struct {
			ObservedAt string           `json:"observedAt"`
			Tenant     *json.RawMessage `json:"tenant"`
			Clusters   *json.RawMessage `json:"clusters"`
		} `json:"capabilities"`
	} `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Path       []any          `json:"path"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func capabilitiesScopeServer() http.Handler {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	sc := clientstest.Clients(
		clientstest.WithPurser(&clientstest.FakePurser{
			GetTenantBillingStatusFn: func(context.Context, string) (*purserpb.GetTenantBillingStatusResponse, error) {
				return &purserpb.GetTenantBillingStatusResponse{RecordingRetentionDays: 30}, nil
			},
			GetSubscriptionFn: func(context.Context, string) (*purserpb.GetSubscriptionResponse, error) {
				return &purserpb.GetSubscriptionResponse{Subscription: &purserpb.TenantSubscription{TierId: "tier-x"}}, nil
			},
			GetBillingTierFn: func(context.Context, string) (*purserpb.BillingTier, error) {
				return &purserpb.BillingTier{Id: "tier-x", Features: &purserpb.BillingFeatures{}}, nil
			},
		}),
		clientstest.WithQuartermaster(&clientstest.FakeQuartermaster{
			GetTenantClusterCapabilitiesFn: func(context.Context, string) (*quartermasterpb.GetTenantClusterCapabilitiesResponse, error) {
				return &quartermasterpb.GetTenantClusterCapabilitiesResponse{Clusters: []*quartermasterpb.TenantClusterCapability{{ClusterId: "cluster-eu"}}}, nil
			},
		}),
	)
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers: &Resolver{Resolver: &resolvers.Resolver{Clients: sc, Logger: logger}},
	})
	srv := handler.New(executable)
	srv.AddTransport(transport.POST{})
	srv.SetErrorPresenter(gatewayerrors.ErrorPresenter(logger))
	return srv
}

func queryCapabilitiesAsToken(t *testing.T, srv http.Handler, permissions ...string) capabilitiesResponse {
	t.Helper()
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, permissions)
	body, err := json.Marshal(map[string]string{
		"query": "{ capabilities { observedAt tenant { platformOperator } clusters { clusterId } } }",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var resp capabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return resp
}

// A token missing a section's scope still reads capabilities: the refused
// section is null with a FORBIDDEN error at its own path naming the scope, and
// the sections it may read resolve.
func TestCapabilitiesReturnsReadableSectionsAndRefusesOthersPerSection(t *testing.T) {
	srv := capabilitiesScopeServer()

	t.Run("default token scopes", func(t *testing.T) {
		resp := queryCapabilitiesAsToken(t, srv, "streams:read", "streams:write", "analytics:read")
		if resp.Data == nil || resp.Data.Capabilities == nil || resp.Data.Capabilities.ObservedAt == "" {
			t.Fatalf("capabilities nulled for a token without placement:read: %+v", resp)
		}
		if resp.Data.Capabilities.Tenant != nil || resp.Data.Capabilities.Clusters != nil {
			t.Fatalf("refused sections resolved: %+v", resp.Data.Capabilities)
		}
		want := map[string]string{"tenant": "billing:read", "clusters": "placement:read"}
		if len(resp.Errors) != len(want) {
			t.Fatalf("errors = %+v, want one per refused section", resp.Errors)
		}
		for _, e := range resp.Errors {
			if len(e.Path) != 2 || e.Path[0] != "capabilities" {
				t.Fatalf("error path = %v, want a section of capabilities", e.Path)
			}
			section, _ := e.Path[1].(string)
			if e.Extensions["code"] != "FORBIDDEN" || e.Extensions["required_scope"] != want[section] {
				t.Fatalf("section %q error extensions = %v, want FORBIDDEN requiring %s", section, e.Extensions, want[section])
			}
		}
	})

	t.Run("placement:read only", func(t *testing.T) {
		resp := queryCapabilitiesAsToken(t, srv, "placement:read")
		if resp.Data == nil || resp.Data.Capabilities == nil || resp.Data.Capabilities.Clusters == nil {
			t.Fatalf("clusters section not returned to a placement:read token: %+v", resp)
		}
		if resp.Data.Capabilities.Tenant != nil || len(resp.Errors) != 1 || resp.Errors[0].Extensions["required_scope"] != "billing:read" {
			t.Fatalf("tenant section = %s, errors = %+v; want null requiring billing:read", string(*nonNilRaw(resp.Data.Capabilities.Tenant)), resp.Errors)
		}
	})

	t.Run("placement:read and billing:read", func(t *testing.T) {
		resp := queryCapabilitiesAsToken(t, srv, "placement:read", "billing:read")
		if len(resp.Errors) != 0 || resp.Data == nil || resp.Data.Capabilities.Tenant == nil || resp.Data.Capabilities.Clusters == nil {
			t.Fatalf("fully scoped token = %+v", resp)
		}
	})
}

func nonNilRaw(raw *json.RawMessage) *json.RawMessage {
	if raw == nil {
		empty := json.RawMessage("null")
		return &empty
	}
	return raw
}
