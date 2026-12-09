package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/sirupsen/logrus"
	gqlast "github.com/vektah/gqlparser/v2/ast"

	"frameworks/api_gateway/graph/generated"
	"frameworks/api_gateway/internal/livepeernetwork"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/resolvers"
)

// networkInventoryBody is a /v1/inventory answer in the coordinator's shape:
// every fact the observer may not have yet is absent. The endpoints are an
// orchestrator that never answered (a documentation-range IP refused before
// dialing), one discovered by DNS and not yet checked, and one up with a
// quote; the observers are a configured prober that never polled, a prober
// with nothing uploaded or pending, and a gateway.
func networkInventoryBody(now time.Time) []byte {
	contract := obs.Resource{Provider: "livepeer", Network: "42161", Environment: "stack", ID: "0xaaaa", URI: "https://192.0.2.10:8935", Active: true,
		CatalogSource: "contract", CatalogSeen: now.Add(-time.Hour), Economics: &obs.Economics{TotalStake: "1000000000000000000", RewardCutPPM: 0, FeeSharePPM: 0}}
	bare := obs.Resource{Provider: "livepeer", Network: "42161", Environment: "stack", ID: "0xbbbb", URI: "https://orch-b:8935", CatalogSeen: now.Add(-time.Hour)}
	endpoints := []obs.Endpoint{
		{ID: "0-never-succeeded", Resource: contract, IP: "192.0.2.10", Authority: "192.0.2.10:8935", Location: obs.Location{Source: "unknown"},
			FirstSeen: now.Add(-time.Hour), DNSSeen: now.Add(-time.Hour), LastCheck: now.Add(-time.Minute), NextCheck: now.Add(time.Minute),
			FailureStreak: 3, CadenceSeconds: 480, Status: "unavailable", Referenced: true,
			Checks: []obs.Check{{ObserverID: "stack-prober-real", ObservedAt: now.Add(-time.Minute), Qualifying: false, FailureKind: "endpoint_policy"}}},
		{ID: "1-unchecked", Resource: bare, IP: "10.0.0.2", Authority: "orch-b:8935", FirstSeen: now, DNSSeen: now, CadenceSeconds: 60, Status: "unknown", Referenced: true},
		{ID: "2-up", Resource: bare, IP: "10.0.0.3", Authority: "orch-b:8935", Location: obs.Location{Latitude: 52.37, Longitude: 4.89, Known: true, Source: "mmdb", Country: "NL"},
			FirstSeen: now.Add(-time.Hour), DNSSeen: now, LastCheck: now.Add(-30 * time.Second), LastSuccess: now.Add(-30 * time.Second), NextCheck: now.Add(30 * time.Second),
			CadenceSeconds: 60, Status: "up", Referenced: true, Capabilities: []string{"transcode"}, Hardware: `{"gpu":"none"}`,
			Price:  &obs.Quote{Numerator: "1200", Denominator: "1", Currency: "wei", Unit: "pixel", ObservedAt: now.Add(-30 * time.Second)},
			Checks: []obs.Check{{ObserverID: "stack-prober-real", ObservedAt: now.Add(-30 * time.Second), Success: true, Qualifying: true, ActualIP: "10.0.0.3", LatencyMS: 12}}},
	}
	observers := []obs.Observer{
		{ID: "configured-never-polled", Kind: "prober", Region: "stack-us", Location: obs.Location{Source: "unknown"}, CollectionStatus: "offline"},
		{ID: "stack-prober-real", Kind: "prober", Region: "stack-us", Location: obs.Location{Latitude: 40.7, Longitude: -74, Known: true, Source: "configured"},
			LastSeen: now, LocationUpdatedAt: now.Add(-time.Hour), CollectionStatus: "idle", Delivery: &obs.DeliveryHealth{CapacityAvailable: true}},
		{ID: "gateway:stack-lp-a", Kind: "gateway", Region: "eu-west", Location: obs.Location{Source: "unknown"}, LastSeen: now, CollectionStatus: "reporting"},
	}
	body, err := json.Marshal(map[string]any{"generated_at": now, "provider": "livepeer", "network": "42161", "environment": "stack",
		"resources": []obs.Resource{contract, bare}, "endpoints": endpoints, "observers": observers})
	if err != nil {
		panic(err)
	}
	return body
}

// networkHistory is a Periscope answer: summaries carry no bucket, and
// observations and work summaries without a quote, work or accounting.
func networkHistory(now time.Time) obs.History {
	start := now.Add(-24 * time.Hour)
	cohort := obs.Cohort{Kind: "discovery", ResourceID: "0xbbbb", IP: "10.0.0.3", Region: "stack-us", Workload: "transcoding", Samples: 2, Successes: 2, QualifiedSamples: 2, P50MS: 12, P95MS: 12, P99MS: 12}
	bucketed := cohort
	bucketed.Bucket = now.Truncate(5 * time.Minute)
	return obs.History{GeneratedAt: now, Start: start, End: now, IntervalSeconds: 300,
		Cohorts: []obs.Cohort{bucketed}, Summaries: []obs.Cohort{cohort}, ResourceSummaries: []obs.Cohort{{Kind: "discovery", ResourceID: "0xbbbb", AllProfiles: true, Samples: 2}},
		Observations: []obs.Metric{
			{EventID: "e1", Timestamp: now.Add(-time.Minute), ObserverID: "stack-prober-real", Region: "stack-us", ProducerKind: "prober", Kind: "discovery", ResourceID: "0xaaaa",
				URI: "https://192.0.2.10:8935", IP: "192.0.2.10", Workload: "transcoding", FailureKind: "endpoint_policy"},
			{EventID: "e2", Timestamp: now.Add(-30 * time.Second), ObserverID: "gateway:stack-lp-a", Region: "eu-west", ProducerKind: "gateway", Kind: "attempt", ResourceID: "0xbbbb",
				URI: "https://orch-b:8935", IP: "10.0.0.3", Workload: "transcoding", ProfileKey: "P144p30fps16x9", Success: true, Qualifying: true, LatencyMS: 300, Attempts: 1,
				Price: &obs.Quote{Numerator: "1500", Denominator: "1000", Currency: "wei", Unit: "pixel", ObservedAt: now.Add(-30 * time.Second)},
				Work:  &obs.WorkFact{Version: 1, RequestDispatched: true}},
		},
		Details: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{"session_id":"s"}`)},
		Work: &obs.WorkHistory{Scope: "frameworks-gateways", Start: start, End: now, IntervalSeconds: 300,
			Summaries: []obs.WorkSummary{{ResourceID: "0xbbbb", IP: "10.0.0.3", Region: "eu-west", DispatchedAttempts: 1}}},
	}
}

type networkHistoryReader struct {
	history obs.History
	err     error
}

func (r networkHistoryReader) GetNetworkObservations(context.Context, *pb.NetworkObservationsRequest) (*pb.NetworkObservationsResponse, error) {
	if r.err != nil {
		return nil, r.err
	}
	raw, err := json.Marshal(r.history)
	return &pb.NetworkObservationsResponse{Json: raw}, err
}

// selectAll is the selection set of every field reachable from the object
// type, so a field added to the schema is covered without editing the query.
func selectAll(schema *gqlast.Schema, typeName string) string {
	fields := []string{}
	for _, f := range schema.Types[typeName].Fields {
		if strings.HasPrefix(f.Name, "__") {
			continue
		}
		named := schema.Types[f.Type.Name()]
		if named.Kind == gqlast.Object {
			fields = append(fields, f.Name+" "+selectAll(schema, named.Name))
		} else {
			fields = append(fields, f.Name)
		}
	}
	return "{ " + strings.Join(fields, " ") + " }"
}

// TestLivepeerNetworkMarshalsEveryAbsentFact runs livepeerNetwork and
// livepeerNetworkDiagnostics through the executable schema with every field
// selected, over an observer inventory and Periscope history in the shapes
// those services return, including every fact they may not have. A non-null
// schema field backed by an absent value nulls the whole query.
func TestLivepeerNetworkMarshalsEveryAbsentFact(t *testing.T) {
	now := time.Now().UTC()
	observer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inventory" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(networkInventoryBody(now))
	}))
	t.Cleanup(observer.Close)
	inventory, err := networkobserver.New(observer.URL, "secret", true)
	if err != nil {
		t.Fatal(err)
	}
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	for _, tc := range []struct {
		name   string
		reader networkHistoryReader
	}{
		{"history available", networkHistoryReader{history: networkHistory(now)}},
		{"history unavailable", networkHistoryReader{err: errors.New("periscope down")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := livepeernetwork.New(livepeernetwork.Config{Observer: inventory, Analytics: tc.reader, TenantIDs: []string{"2f64c7d0-8c66-4b3b-88c4-421f8a3027f2"},
				Token: "service", Network: "42161", Environment: "stack", Logger: logger})
			executable := generated.NewExecutableSchema(generated.Config{Resolvers: &Resolver{Resolver: &resolvers.Resolver{Logger: logger, LivepeerNetwork: service}}})
			srv := handler.New(executable)
			srv.AddTransport(transport.POST{})
			schema := executable.Schema()

			operator := &middleware.UserContext{UserID: "operator", TenantID: "platform", Role: "owner", PlatformOperator: true}
			ctx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyUser, operator), ctxkeys.KeyPlatformOperator, true)
			for field, typeName := range map[string]string{"livepeerNetwork": "LivepeerNetwork", "livepeerNetworkDiagnostics": "LivepeerNetworkDiagnostics"} {
				body, _ := json.Marshal(map[string]any{"query": "{ " + field + " " + selectAll(schema, typeName) + " }"})
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				var out struct {
					Data   map[string]json.RawMessage `json:"data"`
					Errors []json.RawMessage          `json:"errors"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("%s: %v: %s", field, err, rec.Body.String())
				}
				if len(out.Errors) > 0 || string(out.Data[field]) == "null" || len(out.Data[field]) == 0 {
					t.Errorf("%s answered with errors: %s", field, rec.Body.String())
				}
			}
		})
	}
}
