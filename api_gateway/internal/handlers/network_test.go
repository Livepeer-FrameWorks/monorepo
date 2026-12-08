package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc/metadata"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type networkReaderStub struct {
	Request       *pb.NetworkObservationsRequest
	History       obs.History
	Err           error
	Authorization string
}

func (r *networkReaderStub) GetNetworkObservations(ctx context.Context, req *pb.NetworkObservationsRequest) (*pb.NetworkObservationsResponse, error) {
	r.Request = req
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		r.Authorization = strings.Join(md.Get("authorization"), ",")
	}
	if r.Err != nil {
		return nil, r.Err
	}
	raw, _ := json.Marshal(r.History)
	return &pb.NetworkObservationsResponse{Json: raw}, nil
}
func networkFixture(t *testing.T) (*NetworkHandlers, *networkReaderStub, *gin.Engine) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ingest-secret" {
			t.Error("inventory did not use private credential")
		}
		_ = json.NewEncoder(w).Encode(networkobserver.Inventory{Provider: "livepeer", Network: "42161", Environment: "production", Resources: []obs.Resource{}, Endpoints: []obs.Endpoint{{ID: "node", IP: "192.0.2.1", Checks: []obs.Check{{ObserverID: "private-gateway"}}, AssignedObservers: []string{"private-prober"}}}})
	}))
	t.Cleanup(server.Close)
	client, err := networkobserver.New(server.URL, "ingest-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	reader := &networkReaderStub{History: obs.History{Cohorts: []obs.Cohort{}, Summaries: []obs.Cohort{}, Observations: []obs.Metric{{ObserverID: "private-gateway", Kind: "segment"}}, Details: []json.RawMessage{json.RawMessage(`{"session_id":"customer-session"}`)}}}
	h := &NetworkHandlers{Observer: client, Analytics: reader, TenantIDs: []string{"2f64c7d0-8c66-4b3b-88c4-421f8a3027f2"}, Token: "internal-token", Network: "42161", Environment: "production", JWTSecret: []byte("test-key")}
	router := gin.New()
	router.GET("/network", h.Public)
	router.GET("/diagnostics", middleware.RequireJWTAuth(h.JWTSecret), h.Diagnostics)
	return h, reader, router
}
func TestPublicNetworkUsesServerScopeAndRemovesPrivateFields(t *testing.T) {
	_, reader, router := networkFixture(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), "GET", "/network?tenant_id=attacker&details=true", nil))
	if response.Code != 200 {
		t.Fatalf("status %d: %s", response.Code, response.Body)
	}
	if reader.Request.IncludeDetails || len(reader.Request.TenantIds) != 1 || reader.Request.TenantIds[0] != "2f64c7d0-8c66-4b3b-88c4-421f8a3027f2" {
		t.Fatal("public caller altered scope or requested private details")
	}
	for _, secret := range []string{"customer-session", "private-gateway", "private-prober", "ingest-secret", "internal-token"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("public response leaked %s", secret)
		}
	}
	if reader.Authorization != "Bearer internal-token" {
		t.Fatal("analytics did not use internal service auth")
	}
}
func TestNetworkHistoryOutageRetainsInventory(t *testing.T) {
	_, reader, router := networkFixture(t)
	reader.Err = errors.New("internal database error")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), "GET", "/network", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"history_status":"unavailable"`) || !strings.Contains(response.Body.String(), "192.0.2.1") {
		t.Fatalf("inventory lost during analytics outage: %s", response.Body)
	}
	if strings.Contains(response.Body.String(), "internal database error") {
		t.Fatal("public response leaked internal error")
	}
}

func TestPublicNetworkPublishesObserverLocationsWithoutPrivateIdentity(t *testing.T) {
	h, _, router := networkFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"provider":"livepeer","network":"42161","environment":"production","resources":[],"endpoints":[],"observers":[{"id":"private-gateway","kind":"gateway","region":"eu","location":{"known":false}},{"id":"private-prober","kind":"prober","region":"eu","source_ip":"203.0.113.111","delivery":{"sequence":987,"pending_records":9999},"collection_status":"delayed","location":{"known":true,"latitude":52,"longitude":5,"source":"mmdb"}}]}`))
	}))
	t.Cleanup(server.Close)
	client, err := networkobserver.New(server.URL, "ingest-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	h.Observer = client
	var first string
	for range 2 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), "GET", "/network", nil))
		var body struct {
			Inventory struct {
				Observers []obs.Observer `json:"observers"`
			} `json:"inventory"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &body) != nil || len(body.Inventory.Observers) != 2 {
			t.Fatalf("observer locations missing: %d %s", response.Code, response.Body)
		}
		gateway, prober := body.Inventory.Observers[0], body.Inventory.Observers[1]
		if prober.SourceIP != "" || prober.Delivery != nil || prober.CollectionStatus != "delayed" {
			t.Fatalf("public delivery state leaked private diagnostics or lost coverage: %+v", prober)
		}
		if gateway.Kind != "gateway" || gateway.Location.Known || prober.Kind != "prober" || !prober.Location.Valid() || prober.Region != "eu" {
			t.Fatalf("observer role/geography changed: %+v", body.Inventory.Observers)
		}
		if strings.Contains(response.Body.String(), "private-gateway") || strings.Contains(response.Body.String(), "private-prober") || prober.ID == "" || prober.ID == gateway.ID {
			t.Fatal("observer map identities are private, missing or ambiguous")
		}
		if first != "" && first != prober.ID {
			t.Fatal("public observer identity changed between refreshes")
		}
		first = prober.ID
	}
}
func TestNetworkDiagnosticsRequiresPlatformOperator(t *testing.T) {
	h, reader, router := networkFixture(t)
	for _, operator := range []bool{false, true} {
		roles := []string{}
		if operator {
			roles = []string{"platform_operator"}
		}
		token, err := auth.GenerateSessionJWT("user", "2f64c7d0-8c66-4b3b-88c4-421f8a3027f2", "user@example.com", "admin", roles, time.Now(), h.JWTSecret)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/diagnostics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if operator {
			if response.Code != 200 || !reader.Request.IncludeDetails || !strings.Contains(response.Body.String(), "customer-session") || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("operator diagnostics failed: %d %s", response.Code, response.Body)
			}
		} else if response.Code != 403 {
			t.Fatalf("tenant administrator accessed operator diagnostics: %d", response.Code)
		}
	}
}

func TestNetworkDiagnosticsRejectsRevokedSession(t *testing.T) {
	h, _, _ := networkFixture(t)
	revocations := middleware.NewSessionRevocations()
	middleware.EnforceSessionRevocations(revocations)
	t.Cleanup(func() { middleware.EnforceSessionRevocations(nil) })
	revocations.RecordSession("tenant", "operator", "revoked", time.Now())
	for _, sid := range []string{"revoked", "other-device"} {
		t.Run(sid, func(t *testing.T) {
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, auth.Claims{
				UserID: "operator", TenantID: "tenant", SessionID: sid,
				Roles:            []string{auth.RolePlatformOperator},
				RegisteredClaims: jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))},
			}).SignedString(h.JWTSecret)
			if err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.GET("/diagnostics", h.Diagnostics)
			ctx := context.WithValue(context.Background(), ctxkeys.KeyJWTToken, token)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/diagnostics", nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			want := http.StatusOK
			if sid == "revoked" {
				want = http.StatusForbidden
			}
			if response.Code != want {
				t.Fatalf("session %s: status=%d want=%d", sid, response.Code, want)
			}
		})
	}
}

func TestNetworkDiagnosticsUnhydratedProjectionIsRetryable(t *testing.T) {
	h, _, _ := networkFixture(t)
	cache := middleware.NewSessionRevocations()
	cache.RequireSnapshot()
	middleware.EnforceSessionRevocations(cache)
	t.Cleanup(func() { middleware.EnforceSessionRevocations(nil) })
	token, err := auth.GenerateSessionJWT("operator", "tenant", "operator@example.test", "owner", []string{auth.RolePlatformOperator}, time.Time{}, h.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/diagnostics", h.Diagnostics)
	for _, want := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		if want == http.StatusOK {
			cache.ConfirmSnapshot(time.Now(), time.Minute)
		}
		ctx := context.WithValue(context.Background(), ctxkeys.KeyJWTToken, token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/diagnostics", nil))
		if response.Code != want {
			t.Fatalf("same credential status=%d want=%d", response.Code, want)
		}
	}
}

// Probers reach the observer only through Bridge: the public route maps to the
// observer's path, the observer authenticates the prober's own secret, and the
// source address is Bridge's resolved client address, not one the prober sent.
func TestProberRelayForwardsToObserverOverTheMesh(t *testing.T) {
	type seen struct{ method, path, query, auth, forwarded, body string }
	var calls []seen
	observer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls = append(calls, seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-Forwarded-For"), string(raw)})
		if r.Header.Get("Authorization") != "Bearer prober-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		_, _ = w.Write([]byte(`{"assignments":[]}`))
	}))
	t.Cleanup(observer.Close)
	client, err := networkobserver.New(observer.URL, "bridge-inventory-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &NetworkHandlers{Observer: client, ClientIP: func(*http.Request) string { return "203.0.113.9" }}
	router := gin.New()
	router.GET("/network-observer/v1/work", h.ProberRelay("/v1/work"))
	router.POST("/network-observer/v1/work", h.ProberRelay("/v1/work"))
	router.POST("/network-observer/v1/observation-batches", h.ProberRelay("/v1/observation-batches"))
	router.POST("/network-observer/v1/observations", h.ProberRelay("/v1/observations"))
	serve := func(method, target, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		req.Header.Set("X-Forwarded-For", "10.0.0.1")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}

	work := serve(http.MethodGet, "/network-observer/v1/work?observer_id=p1&region=eu", "Bearer prober-secret", "")
	if work.Code != 200 || work.Body.String() != `{"assignments":[]}` || work.Header().Get("Content-Type") != "application/json" || work.Header().Get("Retry-After") != "7" {
		t.Fatalf("work relay = %d %q", work.Code, work.Body)
	}
	ingest := serve(http.MethodPost, "/network-observer/v1/observations", "Bearer prober-secret", `{"id":"b1"}`)
	if ingest.Code != 200 {
		t.Fatalf("observation relay = %d %q", ingest.Code, ingest.Body)
	}
	for _, path := range []string{"/v1/work", "/v1/observation-batches"} {
		response := serve(http.MethodPost, "/network-observer"+path, "Bearer prober-secret", `{"records":[]}`)
		if response.Code != 200 {
			t.Fatalf("new prober relay %s failed: %d", path, response.Code)
		}
	}
	want := []seen{
		{http.MethodGet, "/v1/work", "observer_id=p1&region=eu", "Bearer prober-secret", "203.0.113.9", ""},
		{http.MethodPost, "/v1/observations", "", "Bearer prober-secret", "203.0.113.9", `{"id":"b1"}`},
		{http.MethodPost, "/v1/work", "", "Bearer prober-secret", "203.0.113.9", `{"records":[]}`},
		{http.MethodPost, "/v1/observation-batches", "", "Bearer prober-secret", "203.0.113.9", `{"records":[]}`},
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("observer received %+v, want %+v", calls, want)
	}

	if rejected := serve(http.MethodGet, "/network-observer/v1/work", "Bearer wrong", ""); rejected.Code != http.StatusUnauthorized {
		t.Fatalf("wrong prober secret = %d, want the observer's 401", rejected.Code)
	}
	before := len(calls)
	if anonymous := serve(http.MethodGet, "/network-observer/v1/work", "", ""); anonymous.Code != http.StatusUnauthorized || len(calls) != before {
		t.Fatalf("request without a bearer = %d after %d observer calls, want 401 without relaying", anonymous.Code, len(calls)-before)
	}
	oversized := serve(http.MethodPost, "/network-observer/v1/observations", "Bearer prober-secret", strings.Repeat("x", networkobserver.MaxBodyBytes+1))
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized batch = %d, want 413", oversized.Code)
	}

	unconfigured := gin.New()
	unconfigured.GET("/network-observer/v1/work", (&NetworkHandlers{}).ProberRelay("/v1/work"))
	response := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/network-observer/v1/work", nil)
	req.Header.Set("Authorization", "Bearer prober-secret")
	unconfigured.ServeHTTP(response, req)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("relay without an observer = %d, want 503", response.Code)
	}
}

// A deployment without an observer or a valid scope answers 503 with a code
// clients branch on instead of matching the message.
func TestPublicNetworkNotConfiguredHasAMachineReadableCode(t *testing.T) {
	for name, h := range map[string]*NetworkHandlers{
		"no observer": {},
		"bad scope":   {Observer: &networkobserver.Client{}, Analytics: &networkReaderStub{}, TenantIDs: []string{"not-a-uuid"}},
	} {
		router := gin.New()
		router.GET("/network", h.Public)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/network", nil))
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode %s: %v", name, response.Body.String(), err)
		}
		if response.Code != http.StatusServiceUnavailable || body.Code != "NETWORK_OBSERVATIONS_NOT_CONFIGURED" {
			t.Fatalf("%s: %d %s, want 503 NETWORK_OBSERVATIONS_NOT_CONFIGURED", name, response.Code, response.Body.String())
		}
	}
}

func TestPublicNetworkPublishesChainEconomicsAndIdentitySummaries(t *testing.T) {
	known := obs.Resource{Provider: "livepeer", Network: "42161", Environment: "production", ID: "0xknown", URI: "https://known.example:8935", Active: true, CatalogSource: "contract",
		Economics: &obs.Economics{TotalStake: "4619623433555153133562170", RewardCutPPM: 40000, FeeSharePPM: 510000, LastRewardRound: 4432, CurrentRound: 4432, Block: 531447552}}
	unknown := obs.Resource{Provider: "livepeer", Network: "42161", Environment: "production", ID: "0xunknown", URI: "https://unknown.example:8935", CatalogSource: "advertised"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(networkobserver.Inventory{Provider: "livepeer", Network: "42161", Environment: "production", Resources: []obs.Resource{known, unknown},
			Endpoints: []obs.Endpoint{{ID: "known-endpoint", IP: "192.0.2.1", Resource: known}, {ID: "unknown-endpoint", IP: "192.0.2.2", Resource: unknown}}})
	}))
	t.Cleanup(server.Close)
	client, err := networkobserver.New(server.URL, "ingest-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	reader := &networkReaderStub{History: obs.History{Cohorts: []obs.Cohort{}, Summaries: []obs.Cohort{}, Observations: []obs.Metric{},
		ResourceSummaries: []obs.Cohort{{Kind: "attempt", ResourceID: "0xknown", Samples: 4, Successes: 2, Failures: 1, QualifiedSamples: 3, P95MS: 480, AllProfiles: true}}}}
	h := &NetworkHandlers{Observer: client, Analytics: reader, TenantIDs: []string{"2f64c7d0-8c66-4b3b-88c4-421f8a3027f2"}, Token: "internal-token", Network: "42161", Environment: "production"}
	router := gin.New()
	router.GET("/network", h.Public)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), "GET", "/network", nil))
	if response.Code != 200 {
		t.Fatalf("status %d: %s", response.Code, response.Body)
	}
	var body struct {
		Inventory struct {
			Resources []map[string]json.RawMessage `json:"resources"`
			Endpoints []struct {
				ID       string                     `json:"id"`
				Resource map[string]json.RawMessage `json:"resource"`
			} `json:"endpoints"`
		} `json:"inventory"`
		History struct {
			ResourceSummaries []obs.Cohort `json:"resource_summaries"`
		} `json:"history"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	economics := func(fields map[string]json.RawMessage) (obs.Economics, bool) {
		raw, ok := fields["economics"]
		var e obs.Economics
		if ok && json.Unmarshal(raw, &e) != nil {
			t.Fatalf("invalid economics %s", raw)
		}
		return e, ok
	}
	for _, resource := range body.Inventory.Resources {
		e, ok := economics(resource)
		switch string(resource["id"]) {
		case `"0xknown"`:
			if !ok || e != *known.Economics {
				t.Fatalf("public resource economics = %+v (present %v)", e, ok)
			}
		case `"0xunknown"`:
			if ok {
				t.Fatalf("unknown economics were published as values: %+v", e)
			}
		}
	}
	for _, endpoint := range body.Inventory.Endpoints {
		if _, ok := economics(endpoint.Resource); ok != (endpoint.ID == "known-endpoint") {
			t.Fatalf("endpoint %s economics presence = %v", endpoint.ID, ok)
		}
	}
	if len(body.History.ResourceSummaries) != 1 || !body.History.ResourceSummaries[0].AllProfiles || body.History.ResourceSummaries[0].P95MS != 480 {
		t.Fatalf("identity summaries = %+v", body.History.ResourceSummaries)
	}
}
