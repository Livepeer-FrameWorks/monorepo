package email

import "testing"

func TestIsDisposableAddress(t *testing.T) {
	for address, want := range map[string]bool{
		"someone@mailinator.com":         true,
		"Someone@MAILINATOR.COM ":        true,
		"someone@inbox.mailinator.com":   true,
		"someone@mailinator.com.":        true,
		"someone@gmail.com":              false,
		"someone@example.org":            false,
		"someone@mailinator.com.example": false,
		"no-domain":                      false,
		"":                               false,
		"quoted\"@\"local@yopmail.com":   true,
		"someone@0-mail.com":             true,
		"someone@costcrown.com":          true,
		"someone@company.mailinator.co":  false,
	} {
		if got := IsDisposableAddress(address); got != want {
			t.Errorf("IsDisposableAddress(%q) = %v, want %v", address, got, want)
		}
	}
}

func TestDisposableBlocklistLoaded(t *testing.T) {
	if n := len(vendoredDisposableDomains()); n < 5000 {
		t.Fatalf("disposable blocklist has %d domains, want the vendored list", n)
	}
}
