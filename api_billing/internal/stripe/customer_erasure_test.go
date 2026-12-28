package stripe

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	api "github.com/stripe/stripe-go/v85"
)

// erasureStripe answers like the documented Stripe API: GET and DELETE
// /v1/customers/{id}, GET /v1/customers/search, GET /v1/subscriptions and
// DELETE /v1/subscriptions/{id}.
type erasureStripe struct {
	calls   []string
	deleted bool
	missing bool
	owner   string
	// fail answers a call, by method and path, with a status.
	fail map[string]int
	hang string
	live []string
}

func (s *erasureStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	call := r.Method + " " + r.URL.Path
	s.calls = append(s.calls, call)
	w.Header().Set("Content-Type", "application/json")
	if call == s.hang {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		return
	}
	if code := s.fail[call]; code != 0 {
		w.WriteHeader(code)
		fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"refused"}}`)
		return
	}
	notFound := func() {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such customer"}}`)
	}
	switch {
	case call == "GET /v1/customers/search":
		if s.deleted || s.missing {
			fmt.Fprint(w, `{"object":"search_result","data":[],"has_more":false}`)
			return
		}
		fmt.Fprint(w, `{"object":"search_result","data":[{"id":"cus_1","object":"customer"}],"has_more":false}`)
	case call == "GET /v1/customers/cus_1":
		switch {
		case s.missing:
			notFound()
		case s.deleted:
			fmt.Fprint(w, `{"id":"cus_1","object":"customer","deleted":true}`)
		default:
			fmt.Fprintf(w, `{"id":"cus_1","object":"customer","metadata":{"tenant_id":%q}}`, s.owner)
		}
	case call == "GET /v1/subscriptions":
		var items []string
		for _, id := range s.live {
			items = append(items, fmt.Sprintf(`{"id":%q,"object":"subscription","status":"active"}`, id))
		}
		fmt.Fprintf(w, `{"object":"list","data":[%s],"has_more":false}`, strings.Join(items, ","))
	case strings.HasPrefix(call, "GET /v1/subscriptions/"):
		fmt.Fprintf(w, `{"id":%q,"object":"subscription","status":"active"}`, strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/"))
	case strings.HasPrefix(call, "DELETE /v1/subscriptions/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/")
		s.live = slices.DeleteFunc(s.live, func(live string) bool { return live == id })
		fmt.Fprintf(w, `{"id":%q,"object":"subscription","status":"canceled"}`, id)
	case call == "DELETE /v1/customers/cus_1":
		if s.missing || s.deleted {
			notFound()
			return
		}
		s.deleted = true
		fmt.Fprint(w, `{"id":"cus_1","object":"customer","deleted":true}`)
	default:
		notFound()
	}
}

func erasureStripeClient(t *testing.T, fake *erasureStripe) *Client {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	previous := api.GetBackend(api.APIBackend)
	api.SetBackend(api.APIBackend, api.GetBackendWithConfig(api.APIBackend, &api.BackendConfig{
		URL: api.String(server.URL), MaxNetworkRetries: api.Int64(0), HTTPClient: &http.Client{Timeout: 200 * time.Millisecond},
	}))
	t.Cleanup(func() { api.SetBackend(api.APIBackend, previous) })
	return NewClient(Config{SecretKey: "sk_test_fake", Logger: logging.NewLogger()})
}

func TestEraseCustomerEndsSubscriptionsBeforeTheCustomer(t *testing.T) {
	fake := &erasureStripe{owner: "tenant", live: []string{"sub_1", "sub_2"}}
	client := erasureStripeClient(t, fake)
	if ids, err := client.TenantCustomers(t.Context(), "tenant"); err != nil || !slices.Equal(ids, []string{"cus_1"}) {
		t.Fatalf("customers = %v, %v", ids, err)
	}
	if deleted, err := client.EraseCustomer(t.Context(), "tenant", "cus_1"); err != nil || !deleted {
		t.Fatalf("erase = %v, %v", deleted, err)
	}
	last := len(fake.calls) - 1
	if len(fake.live) != 0 || fake.calls[last] != "DELETE /v1/customers/cus_1" {
		t.Fatalf("live = %v, calls = %q", fake.live, fake.calls)
	}
	// Stripe still answers for a deleted customer, and says that it is deleted.
	if deleted, err := client.EraseCustomer(t.Context(), "tenant", "cus_1"); err != nil || deleted {
		t.Fatalf("repeat = %v, %v", deleted, err)
	}
	if ids, err := client.TenantCustomers(t.Context(), "tenant"); err != nil || len(ids) != 0 {
		t.Fatalf("customers afterwards = %v, %v", ids, err)
	}
}

func TestEraseCustomerThatStripeDoesNotHave(t *testing.T) {
	if deleted, err := erasureStripeClient(t, &erasureStripe{missing: true}).EraseCustomer(t.Context(), "tenant", "cus_1"); err != nil || deleted {
		t.Fatalf("erase = %v, %v", deleted, err)
	}
}

func TestEraseCustomerDoesNotTakeAFailureForSuccess(t *testing.T) {
	for name, fake := range map[string]*erasureStripe{
		"rate limit on read":           {owner: "tenant", fail: map[string]int{"GET /v1/customers/cus_1": 429}},
		"rate limit on delete":         {owner: "tenant", fail: map[string]int{"DELETE /v1/customers/cus_1": 429}},
		"server error":                 {owner: "tenant", fail: map[string]int{"DELETE /v1/customers/cus_1": 500}},
		"subscription stays":           {owner: "tenant", live: []string{"sub_1"}, fail: map[string]int{"DELETE /v1/subscriptions/sub_1": 500}},
		"timeout":                      {owner: "tenant", hang: "DELETE /v1/customers/cus_1"},
		"customer of another account":  {owner: "somebody else"},
		"the key may not read the row": {owner: "tenant", fail: map[string]int{"GET /v1/customers/cus_1": 403}},
	} {
		t.Run(name, func(t *testing.T) {
			if deleted, err := erasureStripeClient(t, fake).EraseCustomer(t.Context(), "tenant", "cus_1"); err == nil || deleted || fake.deleted {
				t.Fatalf("erase = %v, %v", deleted, err)
			}
		})
	}
}
