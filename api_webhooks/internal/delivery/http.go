// Package delivery sends webhook requests: it renders the event body, signs
// it with the Standard Webhooks scheme, makes the HTTP call through a client
// that applies the destination policy to every connection, and runs the
// worker pool that claims, sends, and settles deliveries.
package delivery

import (
	"bytes"
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"time"

	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/webhooksig"
)

const (
	// AttemptTimeout bounds one HTTP attempt, including connect and reading
	// the response.
	AttemptTimeout = 10 * time.Second
	// maxResponseRead is how much of a response body is read.
	maxResponseRead = 4 << 10
	// UserAgent identifies Bosun's requests.
	UserAgent = "FrameWorks-Webhooks/1.0"
)

// Error classes stored with failed attempts.
const (
	ClassHTTPStatus         = "http_status"
	ClassRedirect           = "redirect"
	ClassTimeout            = restream.RequestErrorTimeout
	ClassConnection         = restream.RequestErrorConnection
	ClassTLS                = restream.RequestErrorTLS
	ClassDNS                = restream.RequestErrorDNS
	ClassBlockedDestination = restream.RequestErrorBlocked
	// ClassInternal marks a delivery Bosun could not send for a reason of its
	// own (an unusable signing secret, an event it cannot render). No HTTP
	// attempt is recorded and the endpoint's failure streak is not touched.
	ClassInternal = "internal"
)

// ClientOptions configures NewHTTPClient.
type ClientOptions struct {
	// Policy is applied to the address of every connection. Production uses
	// the zero policy: public destinations only, no exceptions.
	Policy restream.DestinationPolicy
	// RootCAs replaces the system roots; nil uses the system roots.
	RootCAs *x509.CertPool
	// OnlyAddress, when set, refuses every connection to another ip:port in
	// addition to the policy. Tests pin their client to one local receiver
	// with it; production leaves it empty.
	OnlyAddress string
}

// NewHTTPClient returns the client every delivery uses: no proxy, no
// redirects, no connection reuse (each request resolves and dials afresh, so
// the policy sees the current DNS answer), TLS 1.2 or later, and the destination
// policy enforced in the dialer's Control hook after DNS resolution.
func NewHTTPClient(opts ClientOptions) *http.Client {
	return opts.Policy.HTTPClient(restream.ClientOptions{
		Timeout:     AttemptTimeout,
		HTTP2:       true,
		RootCAs:     opts.RootCAs,
		OnlyAddress: opts.OnlyAddress,
	})
}

// Sender makes signed webhook requests.
type Sender struct {
	HTTP *http.Client
	Now  func() time.Time
}

func (s *Sender) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Send posts body to url with webhook-id msgID and one signature per key, and
// classifies the result. A 2xx response is a success; any other response or
// transport error is a failure.
func (s *Sender) Send(ctx context.Context, url, msgID string, body []byte, keys []webhooksig.Key) ledger.Outcome {
	started := s.now()
	out := ledger.Outcome{AttemptedAt: started.UTC()}
	headers, err := webhooksig.Headers(msgID, started, body, keys...)
	if err != nil {
		out.ErrorClass = ClassConnection
		return out
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		out.ErrorClass = ClassConnection
		return out
	}
	req.Header = headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := s.HTTP.Do(req)
	out.Latency = s.now().Sub(started)
	if err != nil {
		out.ErrorClass = restream.RequestErrorClass(err)
		if out.ErrorClass == ClassBlockedDestination {
			// The policy refuses the destination, so a retry of the same
			// delivery is refused again. No response arrived; the excerpt
			// holds the reason for the tenant.
			out.Permanent = true
			out.Excerpt = restream.RequestErrorText(err)
		}
		return out
	}
	defer func() { _ = resp.Body.Close() }()
	// The status code decides the outcome; a body that fails partway keeps
	// the bytes read so far as the excerpt.
	read, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseRead))
	out.Latency = s.now().Sub(started)
	out.StatusCode = resp.StatusCode
	out.Excerpt = string(read)
	if readErr != nil && len(read) == 0 {
		out.Excerpt = "(the response body could not be read)"
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		out.Success = true
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		out.ErrorClass = ClassRedirect
	default:
		out.ErrorClass = ClassHTTPStatus
	}
	return out
}
