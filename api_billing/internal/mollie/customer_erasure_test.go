package mollie

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// erasureMollie answers like the documented Mollie API: GET and DELETE of
// /v2/customers/{id}/subscriptions and /mandates, and DELETE /v2/customers/{id}.
type erasureMollie struct {
	calls   []string
	deleted bool
	missing bool
	fail    map[string]int
	hang    string
	next    string
	ended   map[string]bool
}

func (m *erasureMollie) answer(req *http.Request) (*http.Response, error) {
	call := req.Method + " " + req.URL.Path
	m.calls = append(m.calls, call)
	if call == m.hang {
		return nil, context.DeadlineExceeded
	}
	if m.missing {
		return mollieJSONResponse(404, `{"status":404,"title":"Not Found"}`), nil
	}
	if m.deleted {
		return mollieJSONResponse(410, `{"status":410,"title":"Gone"}`), nil
	}
	if code := m.fail[call]; code != 0 {
		return mollieJSONResponse(code, `{"title":"refused"}`), nil
	}
	const base = "/v2/customers/cst_1"
	switch call {
	case "GET " + base + "/subscriptions":
		if req.URL.Query().Get("from") == "sub_2" {
			return mollieJSONResponse(200, `{"_embedded":{"subscriptions":[{"id":"sub_2","status":"suspended"},{"id":"sub_3","status":"canceled"}]},"_links":{"next":null}}`), nil
		}
		next := m.next
		if next == "" {
			next = "https://mollie.example.test" + base + "/subscriptions?from=sub_2&limit=250"
		}
		return mollieJSONResponse(200, `{"_embedded":{"subscriptions":[{"id":"sub_1","status":"active"}]},"_links":{"next":{"href":"`+next+`"}}}`), nil
	case "GET " + base + "/subscriptions/sub_1":
		if m.ended["sub_1"] {
			return mollieJSONResponse(200, `{"id":"sub_1","status":"canceled"}`), nil
		}
		return mollieJSONResponse(200, `{"id":"sub_1","status":"active"}`), nil
	case "GET " + base + "/mandates":
		return mollieJSONResponse(200, `{"_embedded":{"mandates":[{"id":"mdt_1","status":"valid"}]},"_links":{"next":null}}`), nil
	case "DELETE " + base + "/subscriptions/sub_1", "DELETE " + base + "/subscriptions/sub_2":
		return mollieJSONResponse(200, `{"status":"canceled"}`), nil
	case "DELETE " + base + "/mandates/mdt_1":
		return mollieJSONResponse(204, ""), nil
	case "DELETE " + base:
		m.deleted = true
		return mollieJSONResponse(204, ""), nil
	}
	return nil, errors.New("unexpected call " + call)
}

func TestEraseCustomerEndsSubscriptionsAndMandatesFirst(t *testing.T) {
	fake := &erasureMollie{}
	client := newMollieContractClient(t, fake.answer)
	if deleted, err := client.EraseCustomer(t.Context(), "cst_1"); err != nil || !deleted {
		t.Fatalf("erase = %v, %v", deleted, err)
	}
	var deletions []string
	for _, call := range fake.calls {
		if path, ok := strings.CutPrefix(call, "DELETE /v2/customers/cst_1"); ok {
			deletions = append(deletions, path)
		}
	}
	if !slices.Equal(deletions, []string{"/subscriptions/sub_1", "/subscriptions/sub_2", "/mandates/mdt_1", ""}) {
		t.Fatalf("deletions = %q", deletions)
	}
	if deleted, err := client.EraseCustomer(t.Context(), "cst_1"); err != nil || deleted {
		t.Fatalf("repeat = %v, %v", deleted, err)
	}
}

func TestEraseCustomerThatMollieDoesNotHave(t *testing.T) {
	if deleted, err := newMollieContractClient(t, (&erasureMollie{missing: true}).answer).EraseCustomer(t.Context(), "cst_1"); err != nil || deleted {
		t.Fatalf("erase = %v, %v", deleted, err)
	}
}

func TestEraseCustomerAcceptsASubscriptionThatEndedMeanwhile(t *testing.T) {
	fake := &erasureMollie{fail: map[string]int{"DELETE /v2/customers/cst_1/subscriptions/sub_1": 422}, ended: map[string]bool{"sub_1": true}}
	if deleted, err := newMollieContractClient(t, fake.answer).EraseCustomer(t.Context(), "cst_1"); err != nil || !deleted {
		t.Fatalf("erase = %v, %v", deleted, err)
	}
}

func TestEraseCustomerDoesNotTakeAFailureForSuccess(t *testing.T) {
	for name, fake := range map[string]*erasureMollie{
		"rate limit":           {fail: map[string]int{"DELETE /v2/customers/cst_1": 429}},
		"rate limit on list":   {fail: map[string]int{"GET /v2/customers/cst_1/mandates": 429}},
		"server error":         {fail: map[string]int{"DELETE /v2/customers/cst_1": 503}},
		"timeout":              {hang: "DELETE /v2/customers/cst_1"},
		"mandate stays":        {fail: map[string]int{"DELETE /v2/customers/cst_1/mandates/mdt_1": 500}},
		"subscription stays":   {fail: map[string]int{"DELETE /v2/customers/cst_1/subscriptions/sub_1": 422}},
		"next page elsewhere":  {next: "https://example.com/v2/customers/cst_1/subscriptions"},
		"next page in a cycle": {next: "https://mollie.example.test/v2/customers/cst_1/subscriptions?limit=250"},
	} {
		t.Run(name, func(t *testing.T) {
			if deleted, err := newMollieContractClient(t, fake.answer).EraseCustomer(t.Context(), "cst_1"); err == nil || deleted || fake.deleted {
				t.Fatalf("erase = %v, %v; calls %q", deleted, err, fake.calls)
			}
		})
	}
}

// A customer deleted at Mollie has no subscription that still charges.
func TestHasLiveSubscriptionOfAMissingCustomer(t *testing.T) {
	if live, err := newMollieContractClient(t, (&erasureMollie{missing: true}).answer).HasLiveSubscription(t.Context(), "cst_1", "sub_1"); err != nil || live {
		t.Fatalf("live = %v, %v", live, err)
	}
}
