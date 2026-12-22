package refusal

import (
	"strings"
	"testing"
)

func use(t *testing.T, settings Settings) {
	t.Helper()
	Use(func() Settings { return settings })
	t.Cleanup(func() { Use(nil) })
}

func TestDefaultNoticesNameSupportAndPolicyOnly(t *testing.T) {
	for name, notice := range map[string]Notice{
		"sign-up": Signup(), "network": Network(), "suspended": Suspended(), "deactivated": Deactivated(),
	} {
		if !strings.Contains(notice.Message, DefaultSupportEmail) || notice.SupportEmail != DefaultSupportEmail || notice.SecurityPolicyURL != DefaultSecurityPolicyURL {
			t.Errorf("%s notice = %+v", name, notice)
		}
		for _, hint := range []string{"network", "wallet", "address", "block", "list", "domain", "another", "different", "top up", "balance"} {
			if strings.Contains(strings.ToLower(strings.ReplaceAll(notice.Message, DefaultSecurityPolicyURL, "")), hint+" ") {
				t.Errorf("%s notice hints at the rule with %q: %q", name, hint, notice.Message)
			}
		}
	}
	if Signup() != Network() {
		t.Errorf("the built-in network notice tells the network apart: %q, want %q", Network().Message, Signup().Message)
	}
}

func TestNoticesUseTheConfiguredContacts(t *testing.T) {
	use(t, Settings{SupportEmail: " help@example.test ", SecurityPolicyURL: "https://example.test/policy"})
	got := Suspended()
	want := "This account is suspended. If you think this is a mistake, email help@example.test. Our security policy: https://example.test/policy"
	if got.Message != want {
		t.Fatalf("message = %q, want %q", got.Message, want)
	}
}

func TestConfiguredTextsReplaceTheBuiltInOnes(t *testing.T) {
	use(t, Settings{SignupText: "no sign-up", SuspendedText: "suspended text", NetworkText: "network text"})
	if Signup().Message != "no sign-up" || Suspended().Message != "suspended text" || Network().Message != "network text" {
		t.Fatalf("got %q, %q, %q", Signup().Message, Suspended().Message, Network().Message)
	}
	use(t, Settings{SignupText: "no sign-up"})
	if Network().Message != "no sign-up" {
		t.Fatalf("without a network text the sign-up text applies, got %q", Network().Message)
	}
}

func TestAddToCarriesTheContactFields(t *testing.T) {
	fields := Suspended().AddTo(map[string]any{"code": "X"})
	if fields["code"] != "X" || fields["support_email"] != DefaultSupportEmail || fields["security_policy_url"] != DefaultSecurityPolicyURL {
		t.Fatalf("fields = %v", fields)
	}
}
