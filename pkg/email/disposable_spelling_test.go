package email

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDisposableListMatchesEverySpelling(t *testing.T) {
	for _, address := range []string{
		"user@mailinator\u3002com", "user@mailinator\uff0ecom", "user@mailinator\uff61com", "user@mailinator.com\u3002",
		"user@\uff4d\uff41\uff49linator.com", "user@mail\u00adinator.com", "user@mail\u200binator.com", "user@x\u200dy.mailinator.com",
	} {
		if !IsDisposableAddress(address) || !(&DisposableDomains{}).Contains(address) {
			t.Errorf("%+q is not recognized as disposable", address)
		}
	}
}

func TestDownloadedInternationalizedDomainMatchesEverySpelling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("throw\u00e4way.example\nplain.example\n"))
	}))
	defer server.Close()
	domains := &DisposableDomains{sources: []disposableSource{{url: server.URL, minDomains: 2}}}
	if err := domains.Refresh(context.Background(), server.Client()); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"user@throw\u00e4way.example", "user@THROW\u00c4WAY\u3002example", "user@xn--throwway-4za.example"} {
		if !domains.Contains(address) {
			t.Errorf("%+q is not recognized as disposable", address)
		}
	}
}

func TestMailServerLookupUsesTheNormalizedDomain(t *testing.T) {
	var asked string
	lookup := func(_ context.Context, name string) ([]*net.MX, error) {
		asked = name
		return []*net.MX{{Host: "Mail.Wallywatts.com."}}, nil
	}
	if !UsesDisposableMailServer(context.Background(), lookup, "user@m\u00fcnchen\u3002example") || asked != "xn--mnchen-3ya.example." {
		t.Errorf("mail server lookup asked for %q", asked)
	}
}
