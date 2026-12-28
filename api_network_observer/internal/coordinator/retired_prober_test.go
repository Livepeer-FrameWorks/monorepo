package coordinator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_network_observer/internal/store"
	"github.com/DATA-DOG/go-sqlmock"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

const retiredTestTenant = "11111111-1111-4111-8111-111111111111"

// siteObservers holds a prober silent past the limit, one silent just short of
// it, a configured one silent past it, one that polls again after such a
// silence, and gateways silent past it, silent just short of it and reporting.
func siteObservers(now time.Time) []obs.Observer {
	const day = 24 * time.Hour
	delivery := &obs.DeliveryHealth{CapacityAvailable: true, Assigned: 1, DroppedRecords: 3}
	return []obs.Observer{
		{ID: "configured", Kind: "prober", LastSeen: now.Add(-8 * day), Delivery: delivery},
		{ID: "gateway:gone", Kind: "gateway", LastSeen: now.Add(-7*day - time.Minute)},
		{ID: "gateway:reporting", Kind: "gateway", LastSeen: now},
		{ID: "gateway:silent", Kind: "gateway", LastSeen: now.Add(-7*day + time.Minute)},
		{ID: "retired", Kind: "prober", LastSeen: now.Add(-7*day - time.Minute), Delivery: delivery},
		{ID: "returned", Kind: "prober", LastSeen: now, Delivery: delivery},
		{ID: "silent", Kind: "prober", LastSeen: now.Add(-7*day + time.Minute), Delivery: delivery},
	}
}

func observerRows(t *testing.T, observers []obs.Observer, columns ...string) *sqlmock.Rows {
	t.Helper()
	rows := sqlmock.NewRows(columns)
	for _, o := range observers {
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		if len(columns) == 1 {
			rows.AddRow(raw)
		} else {
			rows.AddRow(o.ID, raw)
		}
	}
	return rows
}

func TestInventoryOmitsRetiredObservers(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	for _, table := range []string{"resources", "endpoints", "observers", "assignments"} {
		rows := sqlmock.NewRows([]string{"id", "document"})
		if table == "observers" {
			rows = observerRows(t, siteObservers(time.Now().UTC()), "id", "document")
		}
		mock.ExpectQuery(regexp.QuoteMeta("FROM network_observer." + table)).WithArgs(retiredTestTenant).WillReturnRows(rows)
	}
	mock.ExpectCommit()
	api := &API{Store: &store.Store{DB: db, TenantID: retiredTestTenant}, Secret: "secret", Definitions: map[string]obs.Observer{"configured": {ID: "configured"}}}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/inventory?include_inactive=true", nil)
	request.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, request)
	var inventory struct {
		Observers []obs.Observer `json:"observers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &inventory); err != nil {
		t.Fatalf("status %d: %v", w.Code, err)
	}
	var got []string
	for _, o := range inventory.Observers {
		got = append(got, o.ID+" "+o.CollectionStatus)
	}
	want := []string{"configured offline", "gateway:reporting reporting", "gateway:silent offline", "returned reporting", "silent offline"}
	if !slices.Equal(got, want) {
		t.Fatalf("listed observers = %q, want %q", got, want)
	}
}

func TestMetricsOmitRetiredProbers(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("FROM network_observer.observation_inbox")).WithArgs(retiredTestTenant).
		WillReturnRows(sqlmock.NewRows([]string{"observer_id", "count", "age"}))
	mock.ExpectQuery(regexp.QuoteMeta("FROM network_observer.inbox_rejections")).WithArgs(retiredTestTenant).
		WillReturnRows(sqlmock.NewRows([]string{"observer_id", "error_code", "records"}).AddRow("retired", "CLOCK_INVALID", 5))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT document FROM network_observer.observers")).WithArgs(retiredTestTenant).
		WillReturnRows(observerRows(t, siteObservers(time.Now().UTC()), "document"))
	api := &API{Store: &store.Store{DB: db, TenantID: retiredTestTenant}, Definitions: map[string]obs.Observer{"configured": {ID: "configured"}}}
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))

	exported := map[string][]string{}
	for line := range strings.Lines(w.Body.String()) {
		name, labels, ok := strings.Cut(line, "{")
		if !ok || !strings.HasPrefix(name, "network_observer_prober_") {
			continue
		}
		_, id, _ := strings.Cut(labels, `observer="`)
		id, _, _ = strings.Cut(id, `"`)
		exported[name] = append(exported[name], id)
	}
	if len(exported) != 6 {
		t.Fatalf("expected the six prober metrics:\n%s", w.Body)
	}
	for name, ids := range exported {
		slices.Sort(ids)
		if want := []string{"configured", "returned", "silent"}; !slices.Equal(ids, want) {
			t.Errorf("%s exported for %q, want %q", name, ids, want)
		}
	}
	// Rejected evidence is a durable count that outlives the prober.
	if want := `network_observer_inbox_rejected_records_total{code="CLOCK_INVALID",observer="retired"} 5`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("scrape lacks %q", want)
	}
}

func TestRetiredProberGetsWorkOnlyAfterPollingAgain(t *testing.T) {
	now := time.Now().UTC()
	s := store.NewState()
	resource := obs.Resource{Provider: "p", Network: "n", Environment: "e", ID: "0xaa", URI: "https://orch.example:8935", Active: true}
	s.Resources[resource.Key()] = resource
	endpoint, err := obs.NewEndpoint(resource, "192.0.2.1", now)
	if err != nil {
		t.Fatal(err)
	}
	s.Endpoints[endpoint.ID] = endpoint
	s.Observers["site"] = obs.Observer{ID: "site", Kind: "prober", LastSeen: now.Add(-8 * 24 * time.Hour)}
	Engine{}.Schedule(s, now)
	if len(s.Assignments) != 0 {
		t.Fatalf("retired prober was assigned work: %+v", s.Assignments)
	}
	if _, kept := s.Observers["site"]; !kept {
		t.Fatal("retired prober's record was deleted")
	}
	s.Observers["site"] = obs.Observer{ID: "site", Kind: "prober", LastSeen: now}
	Engine{}.Schedule(s, now)
	if len(s.Assignments) != 1 {
		t.Fatalf("returned prober has %d assignments, want 1", len(s.Assignments))
	}
}
