package restream

import "errors"

// unresolvedHostText is the public text of a host name that did not resolve.
const unresolvedHostText = "the host name could not be resolved"

// ResolutionError is a failed lookup of a tenant-supplied host. Its text is fit
// to show the tenant. The resolver's own error names the platform's DNS server,
// so only ResolutionCause returns it, for the log.
type ResolutionError struct {
	text  string
	cause error
	kinds []error
}

// NewResolutionError returns an error with a public text that matches kinds and
// keeps cause for ResolutionCause.
func NewResolutionError(text string, cause error, kinds ...error) *ResolutionError {
	return &ResolutionError{text: text, cause: cause, kinds: kinds}
}

func (e *ResolutionError) Error() string { return e.text }

// Unwrap returns the kinds of failure the error matches, never the cause.
func (e *ResolutionError) Unwrap() []error { return e.kinds }

// ResolutionCause returns what the resolver answered when err is or wraps a
// ResolutionError, for a log line. It is nil for any other error.
func ResolutionCause(err error) error {
	var resolution *ResolutionError
	if !errors.As(err, &resolution) {
		return nil
	}
	return resolution.cause
}
