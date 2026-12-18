package livepeernetwork

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_gateway/graph/model"

	"github.com/99designs/gqlgen/graphql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const publicTenant = "2f64c7d0-8c66-4b3b-88c4-421f8a3027f2"

type readerStub struct {
	mu            sync.Mutex
	requests      []*pb.NetworkObservationsRequest
	history       obs.History
	err           error
	authorization string
}

func (r *readerStub) GetNetworkObservations(ctx context.Context, req *pb.NetworkObservationsRequest) (*pb.NetworkObservationsResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		r.authorization = strings.Join(md.Get("authorization"), ",")
	}
	if r.err != nil {
		return nil, r.err
	}
	raw, _ := json.Marshal(r.history)
	return &pb.NetworkObservationsResponse{Json: raw}, nil
}

type inventoryStub struct {
	inventory networkobserver.Inventory
	err       error
	block     chan struct{}
	calls     int
	mu        sync.Mutex
}

func (i *inventoryStub) Inventory(context.Context, bool) (*networkobserver.Inventory, error) {
	i.mu.Lock()
	i.calls++
	i.mu.Unlock()
	if i.block != nil {
		<-i.block
	}
	if i.err != nil {
		return nil, i.err
	}
	copied := i.inventory
	copied.Observers = append([]obs.Observer(nil), i.inventory.Observers...)
	return &copied, nil
}

func fixture() (*Service, *readerStub, *inventoryStub) {
	inventory := &inventoryStub{inventory: networkobserver.Inventory{Provider: "livepeer", Network: "42161", Environment: "production", Resources: []obs.Resource{},
		Endpoints: []obs.Endpoint{{ID: "node", IP: "192.0.2.1", Checks: []obs.Check{{ObserverID: "private-gateway"}}, AssignedObservers: []string{"private-prober"}}},
		Observers: []obs.Observer{
			{ID: "private-gateway", Kind: "gateway", Region: "eu"},
			{ID: "private-prober", Kind: "prober", Region: "eu", SourceIP: "203.0.113.111", Delivery: &obs.DeliveryHealth{Sequence: 987, PendingRecords: 9999}, CollectionStatus: "delayed",
				Location: obs.Location{Known: true, Latitude: 52, Longitude: 5, Source: "mmdb"}},
		}}}
	reader := &readerStub{history: obs.History{Cohorts: []obs.Cohort{}, Summaries: []obs.Cohort{}, Observations: []obs.Metric{{ObserverID: "private-gateway", Kind: "segment"}},
		Details: []json.RawMessage{json.RawMessage(`{"session_id":"customer-session"}`)}}}
	svc := New(Config{Observer: inventory, Analytics: reader, TenantIDs: []string{publicTenant}, Token: "internal-token", Network: "42161", Environment: "production"})
	return svc, reader, inventory
}

func TestPublicUsesServerScopeAndCarriesNoPrivateField(t *testing.T) {
	svc, reader, _ := fixture()
	got, err := svc.Public(context.Background(), Query{Interval: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	req := reader.requests[0]
	if req.IncludeDetails || len(req.TenantIds) != 1 || req.TenantIds[0] != publicTenant {
		t.Fatal("public read altered scope or requested private details")
	}
	if reader.authorization != "Bearer internal-token" {
		t.Fatal("analytics did not use the service identity")
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"customer-session", "private-gateway", "private-prober", "203.0.113.111", "internal-token", "9999"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("public projection carries %s: %s", secret, body)
		}
	}
	gateway, prober := got.Inventory.Observers[0], got.Inventory.Observers[1]
	if *prober.CollectionStatus != "delayed" || !prober.Location.Known || gateway.Location.Known || gateway.Location.Source != "unknown" || prober.ID == gateway.ID || prober.ID == "" {
		t.Fatalf("observers = %+v %+v", gateway, prober)
	}
	again, err := svc.Public(context.Background(), Query{Interval: "5m"})
	if err != nil || again.Inventory.Observers[1].ID != prober.ID {
		t.Fatal("anonymous observer identity changed between reads")
	}
}

func TestHistoryOutageKeepsInventory(t *testing.T) {
	svc, reader, _ := fixture()
	reader.err = errors.New("internal database error")
	got, err := svc.Public(context.Background(), Query{Interval: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	if got.HistoryStatus != model.LivepeerHistoryStatusUnavailable || len(got.Inventory.Endpoints) != 1 || *got.Inventory.Endpoints[0].IP != "192.0.2.1" {
		t.Fatalf("inventory lost during an analytics outage: %+v", got)
	}
}

func TestPublicSharesOneLoadPerWindowAcrossCallers(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 7, 0, time.UTC)
	svc, reader, _ := fixture()
	svc.now = func() time.Time { return now }
	for range 3 {
		if _, err := svc.Public(context.Background(), Query{Interval: "5m"}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Second)
	}
	if len(reader.requests) != 1 {
		t.Fatalf("history read %d times for one 15-second window, want once", len(reader.requests))
	}
	if start := reader.requests[0].TimeRange.Start.AsTime(); start != time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) {
		t.Fatalf("window start = %v, want the floored 15-second boundary", start)
	}
}

func TestPublicSharesOneLoadAcrossExplicitWindowsInOneBoundary(t *testing.T) {
	svc, reader, _ := fixture()
	svc.now = func() time.Time { return time.Date(2026, 12, 8, 12, 0, 20, 0, time.UTC) }
	for i := range 3 {
		end := time.Date(2026, 12, 8, 12, 0, 1+i*3, 123, time.UTC)
		start := end.Add(-6 * time.Hour)
		if _, err := svc.Public(context.Background(), Query{Start: &start, End: &end, Interval: "5m"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(reader.requests) != 1 {
		t.Fatalf("history read %d times for explicit windows inside one 15-second boundary, want once", len(reader.requests))
	}
	tr := reader.requests[0].TimeRange
	if start, end := tr.Start.AsTime(), tr.End.AsTime(); start != time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC) || end != time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) {
		t.Fatalf("window = %v..%v, want both ends floored to the 15-second boundary", start, end)
	}
}

func TestDiagnosticsCarryTheOperatorFields(t *testing.T) {
	svc, reader, _ := fixture()
	got, err := svc.Diagnostics(context.Background(), Query{Interval: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	if !reader.requests[0].IncludeDetails {
		t.Fatal("diagnostics did not request details")
	}
	if len(got.Observations) != 1 || got.Observations[0].ObserverID != "private-gateway" {
		t.Fatalf("observations = %+v", got.Observations)
	}
	if details, ok := got.Observations[0].Details.(map[string]any); !ok || details["session_id"] != "customer-session" {
		t.Fatalf("details = %#v", got.Observations[0].Details)
	}
	if e := got.Endpoints[0]; e.AssignedObservers[0] != "private-prober" || e.Checks[0].ObserverID != "private-gateway" {
		t.Fatalf("endpoint diagnostics = %+v", e)
	}
	if o := got.Observers[1]; o.Delivery == nil || o.Delivery.Sequence != 987 {
		t.Fatalf("observer diagnostics = %+v", o)
	}
}

func TestUnavailableStatesCarryMachineReadableCodes(t *testing.T) {
	code := func(err error) string {
		var gqlErr *gqlerror.Error
		if errors.As(err, &gqlErr) {
			value, _ := gqlErr.Extensions["code"].(string)
			return value
		}
		return ""
	}
	for name, svc := range map[string]*Service{
		"nil service": nil,
		"no observer": New(Config{}),
		"bad scope":   New(Config{Observer: &inventoryStub{}, Analytics: &readerStub{}, TenantIDs: []string{"not-a-uuid"}}),
	} {
		if _, err := svc.Public(context.Background(), Query{}); code(err) != CodeNotConfigured {
			t.Fatalf("%s: err = %v, want %s", name, err, CodeNotConfigured)
		}
	}
	svc, _, inventory := fixture()
	inventory.err = errors.New("observer down")
	if _, err := svc.Public(context.Background(), Query{}); code(err) != CodeUnavailable {
		t.Fatalf("inventory outage: err = %v, want %s", err, CodeUnavailable)
	}
	svc, _, inventory = fixture()
	inventory.inventory.Environment = "staging"
	if _, err := svc.Public(context.Background(), Query{}); code(err) != CodeUnavailable {
		t.Fatalf("namespace mismatch: err = %v, want %s", err, CodeUnavailable)
	}
	start, end := time.Now(), time.Now().Add(-time.Hour)
	if _, err := svc.Public(context.Background(), Query{Start: &start, End: &end}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("inverted window: err = %v", err)
	}
}

func TestPublicCapsConcurrentLoads(t *testing.T) {
	svc, _, inventory := fixture()
	inventory.block = make(chan struct{})
	var wg sync.WaitGroup
	for i := range maxLoads {
		region := string(rune('a' + i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Public(context.Background(), Query{Region: region})
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		active := svc.active
		svc.mu.Unlock()
		if active == maxLoads {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d loads in flight, want %d", active, maxLoads)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := svc.Public(context.Background(), Query{Region: "z"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("ninth load: err = %v, want ResourceExhausted", err)
	}
	close(inventory.block)
	wg.Wait()
}

func TestPublicPublishesChainEconomicsAndResourceSummaries(t *testing.T) {
	known := obs.Resource{ID: "0xknown", URI: "https://known.example:8935", Active: true, CatalogSource: "contract",
		Economics: &obs.Economics{TotalStake: "4619623433555153133562170", RewardCutPPM: 40000, FeeSharePPM: 510000, LastRewardRound: 4432, CurrentRound: 4432, Block: 531447552}}
	unknown := obs.Resource{ID: "0xunknown", URI: "https://unknown.example:8935", CatalogSource: "advertised"}
	svc, reader, inventory := fixture()
	inventory.inventory.Resources = []obs.Resource{known, unknown}
	inventory.inventory.Endpoints = []obs.Endpoint{{ID: "known-endpoint", IP: "192.0.2.1", Resource: known}, {ID: "unknown-endpoint", IP: "192.0.2.2", Resource: unknown}}
	reader.history.ResourceSummaries = []obs.Cohort{{Kind: "attempt", ResourceID: "0xknown", Samples: 4, Successes: 2, Failures: 1, QualifiedSamples: 3, P95MS: 480, AllProfiles: true}}
	got, err := svc.Public(context.Background(), Query{})
	if err != nil {
		t.Fatal(err)
	}
	want := model.LivepeerEconomics{TotalStake: "4619623433555153133562170", RewardCutPpm: 40000, FeeSharePpm: 510000, LastRewardRound: 4432, CurrentRound: 4432, Block: 531447552}
	if e := got.Inventory.Resources[0].Economics; e == nil || *e != want || got.Inventory.Resources[1].Economics != nil {
		t.Fatalf("resource economics = %+v / %+v", got.Inventory.Resources[0].Economics, got.Inventory.Resources[1].Economics)
	}
	if got.Inventory.Endpoints[0].Resource.Economics == nil || got.Inventory.Endpoints[1].Resource.Economics != nil {
		t.Fatal("endpoint economics presence does not follow its resource")
	}
	if s := got.History.ResourceSummaries; len(s) != 1 || !s[0].AllProfiles || s[0].P95Ms != 480 {
		t.Fatalf("resource summaries = %+v", s)
	}
}

// Periscope's whole-window summaries carry no bucket, and LivepeerCohort.bucket
// is Time!, which gqlgen marshals as null for the zero time.
func TestPublicSummariesCarryTheWindowStartAsTheirBucket(t *testing.T) {
	svc, reader, _ := fixture()
	start := time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC)
	reader.history.Start, reader.history.End = start, start.Add(time.Hour)
	reader.history.Cohorts = []obs.Cohort{{Bucket: start.Add(5 * time.Minute), Kind: "discovery", ResourceID: "0xknown", IP: "192.0.2.1", Region: "eu", Samples: 1}}
	reader.history.Summaries = []obs.Cohort{{Kind: "discovery", ResourceID: "0xknown", IP: "192.0.2.1", Region: "eu", Samples: 1}}
	reader.history.ResourceSummaries = []obs.Cohort{{Kind: "discovery", ResourceID: "0xknown", Samples: 1, AllProfiles: true}}
	got, err := svc.Public(context.Background(), Query{})
	if err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string][]*model.LivepeerCohort{"cohorts": got.History.Cohorts, "summaries": got.History.Summaries, "resourceSummaries": got.History.ResourceSummaries} {
		if len(set) != 1 || graphql.MarshalTime(set[0].Bucket) == graphql.Null {
			t.Fatalf("%s = %+v: bucket would marshal as null for a non-null field", name, set)
		}
	}
	if !got.History.Cohorts[0].Bucket.Equal(start.Add(5*time.Minute)) || !got.History.Summaries[0].Bucket.Equal(start) || !got.History.ResourceSummaries[0].Bucket.Equal(start) {
		t.Fatalf("buckets = %v / %v / %v, want the series bucket and the window start %v",
			got.History.Cohorts[0].Bucket, got.History.Summaries[0].Bucket, got.History.ResourceSummaries[0].Bucket, start)
	}
}

// Every caller-chosen window is its own cache entry, and one entry carries up
// to observationLimit observations and cohorts, about 4 MB in production.
// Distinct windows inside one TTL must not hold more than the loads that can
// run at once could share.
func TestPublicCacheHoldsAtMostTwiceTheConcurrentLoads(t *testing.T) {
	svc, _, _ := fixture()
	end := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for i := range 4 * maxLoads {
		start := end.Add(-time.Duration(i+1) * time.Hour)
		if _, err := svc.Public(context.Background(), Query{Start: &start, End: &end, Interval: "5m"}); err != nil {
			t.Fatal(err)
		}
	}
	if held := len(svc.public.Snapshot()); held > 2*maxLoads {
		t.Fatalf("public cache holds %d windows, want at most %d", held, 2*maxLoads)
	}
}
