package restream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The text of a failed lookup can be shown to the tenant; the resolver's
// answer is only in ResolutionCause.
func TestFailedLookupTextNamesNoResolver(t *testing.T) {
	for name, failure := range map[string]error{
		"no such host": &net.DNSError{Err: "no such host", Name: "gone.example", Server: "10.0.0.53:53", IsNotFound: true},
		"timeout":      &net.DNSError{Err: "read udp 10.0.0.9:41000->10.0.0.53:53: i/o timeout", Name: "gone.example", Server: "10.0.0.53:53", IsTimeout: true},
	} {
		policy := DestinationPolicy{LookupIP: func(context.Context, string) ([]net.IP, error) { return nil, failure }}
		target, _ := url.Parse("https://gone.example/hook")
		_, webhookErr := ValidateWebhookURL(context.Background(), policy, target.String())
		for check, err := range map[string]error{"ValidateURI": policy.ValidateURI(context.Background(), target), "ValidateWebhookURL": webhookErr} {
			if err == nil || strings.Contains(err.Error(), "10.0.0.") {
				t.Errorf("%s, %s: text = %v", check, name, err)
			}
			if cause := ResolutionCause(err); !errors.Is(cause, failure) {
				t.Errorf("%s, %s: cause = %v, want the resolver's answer", check, name, cause)
			}
		}
	}
	if cause := ResolutionCause(ErrBlockedHost); cause != nil {
		t.Errorf("cause of a policy refusal = %v, want none", cause)
	}
}

// AdmitRedirect is asked about each hop before it is dialed, and its error
// ends the request.
func TestAdmitRedirectIsAskedPerHop(t *testing.T) {
	refused := errors.New("refused by the caller")
	end := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the refused hop was requested") }))
	defer end.Close()
	middle := httptest.NewServer(http.RedirectHandler(strings.Replace(end.URL, "127.0.0.1", "127.0.0.2", 1), http.StatusFound))
	defer middle.Close()
	start := httptest.NewServer(http.RedirectHandler(middle.URL, http.StatusFound))
	defer start.Close()
	_, loopback, _ := net.ParseCIDR("127.0.0.0/8")
	var asked []string
	client := DestinationPolicy{AllowedCIDRs: []*net.IPNet{loopback}}.HTTPClient(ClientOptions{MaxRedirects: 5, AdmitRedirect: func(_ context.Context, host string) error {
		asked = append(asked, host)
		if host == "127.0.0.2" {
			return refused
		}
		return nil
	}})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, start.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, refused) || strings.Join(asked, " ") != "127.0.0.1 127.0.0.2" {
		t.Fatalf("err = %v after asking %q", err, asked)
	}
}
