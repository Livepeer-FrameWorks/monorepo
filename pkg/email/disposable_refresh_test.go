package email

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func listOf(count int, extra ...string) string {
	var list strings.Builder
	list.WriteString("# comment\n\n")
	for i := range count {
		fmt.Fprintf(&list, "burner-%d.example\n", i)
	}
	for _, domain := range extra {
		list.WriteString(domain + "\n")
	}
	return list.String()
}

func refreshFrom(t *testing.T, status int, body string) (*DisposableDomains, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	domains := &DisposableDomains{sources: []disposableSource{{url: server.URL, minDomains: 100}}}
	return domains, domains.Refresh(context.Background(), server.Client())
}

func TestDisposableRefreshAddsDomains(t *testing.T) {
	domains, err := refreshFrom(t, http.StatusOK, listOf(200, "Fresh-Burner.example"))
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]bool{
		"a@fresh-burner.example":     true,
		"a@sub.fresh-burner.example": true,
		"a@mailinator.com":           true, // vendored, absent from the download
		"a@customer.example":         false,
	} {
		if got := domains.Contains(address); got != want {
			t.Errorf("Contains(%q) = %v, want %v", address, got, want)
		}
	}
}

// A wrong or hostile download must not lock out ordinary customers.
func TestDisposableRefreshNeverListsProvidersOrSuffixes(t *testing.T) {
	domains, err := refreshFrom(t, http.StatusOK, listOf(200, "gmail.com", "privaterelay.appleid.com", "simplelogin.com", "com", "co.uk", "it.com"))
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"a@gmail.com", "a@privaterelay.appleid.com", "a@simplelogin.com", "a@business.com", "a@business.co.uk", "a@business.it.com"} {
		if domains.Contains(address) {
			t.Errorf("%s is refused after a refresh", address)
		}
	}
}

func TestDisposableRefreshRejectsBadDownloads(t *testing.T) {
	for name, download := range map[string]struct {
		status int
		body   string
	}{
		"server error": {http.StatusInternalServerError, listOf(200)},
		"truncated":    {http.StatusOK, listOf(20)},
		"html page":    {http.StatusOK, strings.Repeat("<p>not a list</p>\n", 500)},
		"too many":     {http.StatusOK, listOf(maxDisposableDomains + 1)},
		"too large":    {http.StatusOK, listOf(200) + strings.Repeat("#", maxDisposableListBytes)},
	} {
		domains, err := refreshFrom(t, download.status, download.body)
		if err == nil {
			t.Errorf("%s: refresh succeeded", name)
		}
		if domains.Contains("a@burner-1.example") || !domains.Contains("a@mailinator.com") {
			t.Errorf("%s: want only the vendored list", name)
		}
	}
}

func TestDisposableRefreshKeepsLastGoodDownload(t *testing.T) {
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(listOf(200)))
	}))
	defer server.Close()
	domains := &DisposableDomains{sources: []disposableSource{{url: server.URL, minDomains: 100}}}
	if err := domains.Refresh(context.Background(), server.Client()); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := domains.Refresh(context.Background(), server.Client()); err == nil {
		t.Fatal("refresh from a failing server succeeded")
	}
	if !domains.Contains("a@burner-1.example") {
		t.Fatal("a failed refresh dropped the last good list")
	}
}

func TestUsesDisposableMailServer(t *testing.T) {
	records := map[string][]*net.MX{
		"new-burner.example.": {{Host: "Mail.WallyWatts.com."}},
		"second.example.":     {{Host: "mx.example."}, {Host: "mail2.mailinator.com."}},
		"company.example.":    {{Host: "route1.mx.cloudflare.net."}, {Host: "aspmx.l.google.com."}},
		"lookalike.example.":  {{Host: "notmail.wallywatts.com."}},
	}
	lookup := func(_ context.Context, name string) ([]*net.MX, error) {
		if mx, ok := records[name]; ok {
			return mx, nil
		}
		return nil, errors.New("server misbehaving")
	}
	for address, want := range map[string]bool{
		"a@new-burner.example": true,
		"a@New-Burner.example": true,
		"a@second.example":     true,
		"a@company.example":    false,
		"a@lookalike.example":  false,
		"a@unresolved.example": false,
		"no-domain":            false,
		"a@":                   false,
	} {
		if got := UsesDisposableMailServer(context.Background(), lookup, address); got != want {
			t.Errorf("UsesDisposableMailServer(%q) = %v, want %v", address, got, want)
		}
	}
}
