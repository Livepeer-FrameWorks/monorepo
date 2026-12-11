package noderelay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

var (
	// ErrPlainHTTP marks a request to another node over plain HTTP. It wraps
	// ErrRefused, and its text never contains the URL.
	ErrPlainHTTP = fmt.Errorf("%w: plain HTTP to another node", ErrRefused)
	// ErrRedirect marks a redirect, which is never followed.
	ErrRedirect = errors.New("relay request was redirected")
	// ErrStalled marks a response body that stopped arriving.
	ErrStalled = errors.New("relay response stalled")
)

const (
	dialTimeout           = 10 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	defaultResponseHeader = 30 * time.Second
	defaultReadStall      = 30 * time.Second
)

// HTTPTimeouts bounds two parts of a request. No timeout covers a whole
// download, as media can take long to transfer. Zero selects 30 seconds.
type HTTPTimeouts struct {
	// ResponseHeader is the time from sending a request to its response headers.
	ResponseHeader time.Duration
	// ReadStall is how long one read of a response body may wait for data.
	// Time between reads does not count.
	ReadStall time.Duration
}

func (t HTTPTimeouts) withDefaults() HTTPTimeouts {
	if t.ResponseHeader <= 0 {
		t.ResponseHeader = defaultResponseHeader
	}
	if t.ReadStall <= 0 {
		t.ReadStall = defaultReadStall
	}
	return t
}

// HTTPClients holds one client for each address policy. They share no
// connections, so a connection that only one policy allows is never reused
// under the other. Clients of the zero value refuse every request.
type HTTPClients struct {
	public, private *HTTPClient
}

// NewHTTPClients returns clients with their own connection pools. Create them
// once and share them.
func NewHTTPClients(timeouts HTTPTimeouts) *HTTPClients {
	timeouts = timeouts.withDefaults()
	return &HTTPClients{
		public:  newHTTPClient(newTransport(publicPolicy(), timeouts, nil), timeouts.ReadStall),
		private: newHTTPClient(newTransport(privatePolicy(), timeouts, nil), timeouts.ReadStall),
	}
}

// For returns the client to use for one node's requests to another.
// privateAllowed is the result of PrivateAddressesAllowed for their clusters,
// and false, also when there is no decision, allows public addresses only.
func (c *HTTPClients) For(privateAllowed bool) *HTTPClient {
	if privateAllowed {
		return c.private
	}
	return c.public
}

// HTTPClient sends HTTP requests to another node. It checks every address it
// connects to, uses no proxy, follows no redirects and keeps no cookies. The
// errors of Do and of response bodies contain nothing from the request URL or
// headers, and nothing that the node sent.
type HTTPClient struct {
	client    http.Client
	transport *http.Transport
	readStall time.Duration
	// plainHTTP lets this package's tests reach plain listeners. No client
	// that the package returns sets it.
	plainHTTP bool
}

func newHTTPClient(transport *http.Transport, readStall time.Duration) *HTTPClient {
	return &HTTPClient{client: http.Client{Transport: refuseRedirects{transport}}, transport: transport, readStall: readStall}
}

func newDialer(policy restream.DestinationPolicy, resolver *net.Resolver) *net.Dialer {
	return &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second, Control: policy.DialControl(), Resolver: resolver}
}

// newTransport does not start from http.DefaultTransport, which uses the proxy
// settings of the environment.
func newTransport(policy restream.DestinationPolicy, timeouts HTTPTimeouts, resolver *net.Resolver) *http.Transport {
	dialer := newDialer(policy, resolver)
	// HTTP/1.1 only: ending a stalled read closes its connection, so a request
	// for the rest of the media gets a new one.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		Protocols:              protocols,
		TLSHandshakeTimeout:    tlsHandshakeTimeout,
		ResponseHeaderTimeout:  timeouts.ResponseHeader,
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConns:           100,
		MaxResponseHeaderBytes: 1 << 20,
		// Media is already compressed, and byte ranges refer to it as stored.
		DisableCompression: true,
	}
}

// Do sends req like http.Client.Do, and the caller must close the response
// body. Failed connections can be told apart with errors.Is and errors.As:
// restream.ErrDialBlocked, ErrRedirect, ErrStalled, context errors,
// syscall.Errno, io.ErrUnexpectedEOF and a Timeout method. A plain HTTP URL
// is refused with ErrPlainHTTP before anything connects: these requests carry
// relay grants and media between nodes, often across the internet.
func (c *HTTPClient) Do(req *http.Request) (*http.Response, error) {
	if c == nil || c.transport == nil || req == nil || req.URL == nil || req.URL.User != nil || req.URL.Hostname() == "" ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, ErrRefused
	}
	if req.URL.Scheme != "https" && !c.plainHTTP {
		return nil, ErrPlainHTTP
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	resp, err := c.client.Do(req.WithContext(ctx))
	if err != nil {
		safe := safeError(err, ctx.Err())
		cancel(nil)
		return nil, safe
	}
	resp.Body = &stallBoundBody{body: resp.Body, ctx: ctx, cancel: cancel, stall: c.readStall}
	return resp, nil
}

// refuseRedirects keeps redirects from http.Client, which would read their
// Location, show it in errors and follow it.
type refuseRedirects struct{ transport *http.Transport }

func (t refuseRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		_ = resp.Body.Close() //nolint:errcheck // The response is not used.
		return nil, ErrRedirect
	}
	return resp, nil
}

// stallBoundBody ends its request when one read gets no data for too long.
type stallBoundBody struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  time.Duration
}

func (b *stallBoundBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(b.stall, func() { b.cancel(ErrStalled) })
	n, err := b.body.Read(p)
	timer.Stop()
	switch {
	case err == nil || err == io.EOF: //nolint:errorlint // Readers return io.EOF itself at the end.
		return n, err
	case errors.Is(context.Cause(b.ctx), ErrStalled):
		return n, ErrStalled
	}
	return n, safeError(err, b.ctx.Err())
}

func (b *stallBoundBody) Close() error {
	err := b.body.Close()
	ctxErr := b.ctx.Err()
	b.cancel(nil)
	if err != nil {
		return safeError(err, ctxErr)
	}
	return nil
}

// requestError replaces an error whose text may hold the request URL or what
// the node sent. cause is an error whose text holds neither, or nil.
type requestError struct {
	reason  string
	cause   error
	timeout bool
}

func (e *requestError) Error() string { return "relay request failed: " + e.reason }
func (e *requestError) Unwrap() error { return e.cause }
func (e *requestError) Timeout() bool { return e.timeout }

// safeError also takes the error of the request's context, which alone shows
// that the caller gave up. net/http reports the cause that a caller canceled
// with, which can be any error, and its own timeouts match
// context.DeadlineExceeded.
func safeError(err, ctxErr error) error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	safe := &requestError{reason: "invalid or incomplete response"}
	var timeout interface{ Timeout() bool }
	safe.timeout = errors.As(err, &timeout) && timeout.Timeout()
	var blocked *restream.DialBlockedError
	var errno syscall.Errno
	var dnsError *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.As(err, &blocked):
		safe.reason, safe.cause = "address not allowed", restream.ErrDialBlocked
	case errors.Is(err, ErrRedirect):
		safe.reason, safe.cause = "redirect refused", ErrRedirect
	case errors.Is(ctxErr, context.Canceled):
		safe.reason, safe.cause = "canceled", context.Canceled
	case errors.Is(ctxErr, context.DeadlineExceeded):
		safe.timeout = true
		safe.reason, safe.cause = "deadline exceeded", context.DeadlineExceeded
	case errors.As(err, &dnsError):
		safe.reason = "host name lookup failed"
	case errors.As(err, &certificate):
		safe.reason = "certificate not accepted"
	case errors.As(err, &errno):
		safe.reason, safe.cause = errno.Error(), errno
	case safe.timeout:
		safe.reason = "timeout"
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		safe.reason, safe.cause = "connection closed early", io.ErrUnexpectedEOF
	}
	return safe
}
