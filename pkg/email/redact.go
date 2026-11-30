package email

import (
	"net/url"
	"regexp"
	"strings"
)

// RedactAddress masks an email address for logs. It keeps the first character
// and the domain, so a delivery problem can still be traced to a mail provider.
// Anything that isn't a single local@domain pair is fully masked.
func RedactAddress(address string) string {
	address = strings.TrimSpace(address)
	if address == "" {
		return ""
	}
	local, domain, found := strings.Cut(address, "@")
	if !found || strings.Contains(domain, "@") {
		return "[redacted]"
	}
	if local == "" {
		return "***@" + domain
	}
	return string([]rune(local)[0]) + "***@" + domain
}

// RedactAddressInError masks address in err's text, including where it is
// query-escaped in a request URL. It ignores case because servers may repeat
// the address in the case they store it. errors.Is and errors.As still reach
// the original error.
func RedactAddressInError(err error, address string) error {
	address = strings.TrimSpace(address)
	if err == nil || address == "" {
		return err
	}
	text, masked := err.Error(), RedactAddress(address)
	for _, form := range []string{address, url.QueryEscape(address)} {
		text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(form)).ReplaceAllLiteralString(text, masked)
	}
	return &redactedError{err: err, text: text}
}

type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }
