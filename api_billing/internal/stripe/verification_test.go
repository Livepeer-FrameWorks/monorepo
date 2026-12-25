package stripe

import (
	"strings"
	"testing"
)

// The text names what a verified account turns on. Stripe refuses a custom text
// above 1200 characters.
func TestVerificationSubmitMessage(t *testing.T) {
	for _, want := range []string{"No charge is made", "restreaming", "video imports from a URL"} {
		if !strings.Contains(verificationSubmitMessage, want) {
			t.Errorf("message lacks %q", want)
		}
	}
	if len(verificationSubmitMessage) > 1200 {
		t.Errorf("message has %d characters", len(verificationSubmitMessage))
	}
}
