package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"

	"frameworks/api_sidecar/internal/storage"
)

// upstreamBounds limits each phase of a platform upstream fetch (S3 presigned
// GETs and peer-relay pulls). Peers have their own fixed dial and TLS bounds.
type upstreamBounds struct {
	dial           time.Duration
	tlsHandshake   time.Duration
	responseHeader time.Duration
	// readStall is how long one body read may wait for a byte.
	readStall time.Duration
}

// relayUpstreamBounds are the bounds New gives the platform upstream client.
// The response-header bound matches relayWriteStallTimeout: a peer relay
// answers a block only once its own cold fetch produced the first byte. The
// read-stall bound is half of Mist's source read budget: Mist abandons a read
// that got no data for mistSourceReadTimeout, so a stalled fetch is given up
// and resumed early enough for the resumed bytes to reach Mist before it does.
var relayUpstreamBounds = upstreamBounds{
	dial:           tenantSourceDialTimeout,
	tlsHandshake:   tenantSourceTLSDialTimeout,
	responseHeader: relayWriteStallTimeout,
	readStall:      mistSourceReadTimeout / 2,
}

// upstreamTarget is where an artifact's bytes are fetched from: the upstream
// URL, the peer-relay grant sent with it (empty for S3), and the client for it.
type upstreamTarget struct {
	url     string
	grantID string
	client  upstreamClient
}

// upstreamClient sends requests to one kind of upstream: storage, peers under
// one address policy, or tenant-supplied sources.
type upstreamClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// doUpstream sends req and returns errors without its URL, whose query is the
// credential of a presigned request. The error reaches logs, responses and job
// results.
func doUpstream(client upstreamClient, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, storage.WithoutURL(err)
	}
	return resp, nil
}

// newPeerClients returns the clients for other nodes' relays. They have the
// same bounds as storage fetches, but check every address they connect to, use
// no proxy and follow no redirects.
func newPeerClients(b upstreamBounds) func(privateAllowed bool) upstreamClient {
	clients := noderelay.NewHTTPClients(noderelay.HTTPTimeouts{ResponseHeader: b.responseHeader, ReadStall: b.readStall})
	return func(privateAllowed bool) upstreamClient { return clients.For(privateAllowed) }
}

// errUpstreamStalled is the read error of an upstream body that produced no
// byte within the read-stall bound.
var errUpstreamStalled = errors.New("upstream read stalled")

// newRelayUpstreamClient returns the client for S3 fetches.
func newRelayUpstreamClient(b upstreamBounds) *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.DialContext = (&net.Dialer{Timeout: b.dial, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = b.tlsHandshake
	tr.ResponseHeaderTimeout = b.responseHeader
	// HTTP/1.1 only: a read the stall bound cancels closes its own connection, so
	// the resume dials a fresh one. Over HTTP/2 the resume would share the
	// connection that went silent and wait out the response header bound.
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	// Clone retains the default transport's ALPN offer even when its HTTP/2
	// handler is disabled. Advertise only the protocol this transport speaks.
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return &http.Client{Transport: &stallBoundTransport{base: tr, readStall: b.readStall}}
}

// stallBoundTransport ends a response whose body stops producing bytes: every
// body Read that waits longer than readStall cancels the request, and that
// Read returns errUpstreamStalled. Time the caller spends between Reads (a
// slow client write) does not count.
type stallBoundTransport struct {
	base      http.RoundTripper
	readStall time.Duration
	// singleTry leaves waiting for the headers of a range request to the base
	// transport's own bound.
	singleTry bool
}

func (t *stallBoundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A range request without an answer is sent again on a fresh connection,
	// waited for longer each time: one silent connection must not use up the
	// time Mist keeps asking for the bytes (five reads of mistSourceReadTimeout).
	// The last try has the transport's own bound, so a slow store can still
	// populate the shared fill after a reader leaves.
	if !t.singleTry && req.Method == http.MethodGet && req.Body == nil && req.Header.Get("Range") != "" && t.readStall > 0 {
		for _, budget := range []time.Duration{t.readStall / 2, t.readStall, 2 * t.readStall} {
			resp, err := t.roundTrip(req, budget)
			if !errors.Is(err, errRangeHeadersStalled) || req.Context().Err() != nil {
				return resp, err
			}
		}
	}
	return t.roundTrip(req, 0)
}

var errRangeHeadersStalled = errors.New("S3 range response headers stalled")

func (t *stallBoundTransport) roundTrip(req *http.Request, headerBudget time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	var timer *time.Timer
	if headerBudget > 0 {
		timer = time.AfterFunc(headerBudget, func() { cancel(errRangeHeadersStalled) })
	}
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if timer != nil && !timer.Stop() {
		cancel(errRangeHeadersStalled)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, context.Cause(ctx)
	}
	if err != nil {
		cancel(nil)
		return nil, err
	}
	if t.readStall > 0 {
		resp.Body = &stallBoundBody{body: resp.Body, ctx: ctx, cancel: cancel, stall: t.readStall}
	} else {
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel(nil)
	return err
}

type stallBoundBody struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  time.Duration

	mu    sync.Mutex
	timer *time.Timer
}

func (b *stallBoundBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.timer == nil {
		b.timer = time.AfterFunc(b.stall, func() { b.cancel(errUpstreamStalled) })
	} else {
		b.timer.Reset(b.stall)
	}
	b.mu.Unlock()
	n, err := b.body.Read(p)
	b.mu.Lock()
	b.timer.Stop()
	b.mu.Unlock()
	if err != nil && errors.Is(context.Cause(b.ctx), errUpstreamStalled) {
		return n, fmt.Errorf("%w: no body byte for %s", errUpstreamStalled, b.stall)
	}
	return n, err
}

func (b *stallBoundBody) Close() error {
	b.mu.Lock()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	err := b.body.Close()
	b.cancel(nil)
	return err
}
