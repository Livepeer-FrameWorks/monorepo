// Package refusal holds the notices shown to someone whose sign-up, sign-in,
// link or account FrameWorks refuses. Every public surface takes its text from
// here. A notice never says which rule matched: the caller who is refused may
// be testing exactly that. Operators read the rule in the log and the metric.
package refusal

import (
	"fmt"
	"strings"
	"sync/atomic"
)

const (
	DefaultSupportEmail      = "support@frameworks.network"
	DefaultSecurityPolicyURL = "https://frameworks.network/security"
)

// Settings are the operator's choices. Empty fields use the built-in ones.
type Settings struct {
	SupportEmail      string
	SecurityPolicyURL string
	SignupText        string
	SuspendedText     string
	NetworkText       string
}

// Notice is one refusal as it is shown.
type Notice struct {
	Message           string
	SupportEmail      string
	SecurityPolicyURL string
}

// AddTo adds the contact fields to a JSON body or GraphQL extensions.
func (n Notice) AddTo(fields map[string]any) map[string]any {
	fields["support_email"] = n.SupportEmail
	fields["security_policy_url"] = n.SecurityPolicyURL
	return fields
}

var source atomic.Pointer[func() Settings]

// Use makes every notice read its settings from read, so a configuration
// reload takes effect. Nil returns to the built-in texts.
func Use(read func() Settings) {
	if read == nil {
		source.Store(nil)
		return
	}
	source.Store(&read)
}

func settings() Settings {
	var s Settings
	if read := source.Load(); read != nil {
		s = (*read)()
	}
	s.SupportEmail = orDefault(s.SupportEmail, DefaultSupportEmail)
	s.SecurityPolicyURL = orDefault(s.SecurityPolicyURL, DefaultSecurityPolicyURL)
	return s
}

func orDefault(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

func (s Settings) notice(override, lead string) Notice {
	return Notice{
		Message: orDefault(override, fmt.Sprintf("%s If you think this is a mistake, email %s. Our security policy: %s",
			lead, s.SupportEmail, s.SecurityPolicyURL)),
		SupportEmail: s.SupportEmail, SecurityPolicyURL: s.SecurityPolicyURL,
	}
}

// Signup refuses a sign-up, a sign-in or the link of a wallet or mailbox.
func Signup() Notice {
	s := settings()
	return s.notice(s.SignupText, "We can't accept this sign-up, sign-in or link.")
}

// Network refuses a sign-up because of where it comes from. Unless an operator
// configured a separate text it reads like Signup.
func Network() Notice {
	s := settings()
	if strings.TrimSpace(s.NetworkText) == "" {
		return Signup()
	}
	return s.notice(s.NetworkText, "")
}

// Suspended refuses an account that a platform operator suspended. It is not
// for a billing suspension, which a payment lifts.
func Suspended() Notice {
	s := settings()
	return s.notice(s.SuspendedText, "This account is suspended.")
}

// Deactivated refuses a user who is deactivated in an account that is not
// suspended.
func Deactivated() Notice {
	return settings().notice("", "This user is deactivated.")
}
