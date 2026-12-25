package restream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// maxClientResponseHeaderBytes bounds the response headers of a
// tenant-controlled server.
const maxClientResponseHeaderBytes = 64 << 10

// ClientOptions configures DestinationPolicy.HTTPClient. A zero timeout is no
// limit of its own.
type ClientOptions struct {
	// Timeout bounds a whole request, including reading the response body.
	Timeout time.Duration
	// DialTimeout, TLSHandshakeTimeout and ResponseHeaderTimeout bound the
	// phases of a request whose body may take long to transfer.
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	// MaxRedirects is how many redirects are followed. 0 returns a redirect as
	// the response.
	MaxRedirects int
	// AdmitRedirect, when set, is asked about the host of every redirect before
	// it is followed, after the policy admitted it. Its error ends the request.
	AdmitRedirect func(ctx context.Context, host string) error
	// AdmitAddress, when set, is asked about the IP address of every connection
	// before it is made, after the policy admitted it, and about the IPv4
	// address behind a NAT64 or 6to4 address. ctx has the values of the
	// request's context. Its error ends the connection.
	AdmitAddress func(ctx context.Context, address string) error
	// HTTP2 offers HTTP/2.
	HTTP2 bool
	// KeepAlive reuses connections. Without it every request resolves and
	// dials afresh, so the policy sees the current DNS answer.
	KeepAlive bool
	// RootCAs replaces the system roots; nil uses the system roots.
	RootCAs *x509.CertPool
	// OnlyAddress, when set, refuses every connection to another ip:port in
	// addition to the policy. Tests pin their client to one local receiver
	// with it; production leaves it empty.
	OnlyAddress string
}

// HTTPClient returns the client for requests to a URL a tenant controls. The
// policy's blocked hosts are applied to the name of every connection, and the
// policy to its address after DNS resolution, redirects included. It never uses
// the proxy settings of the environment: a proxy would connect in its place, to
// an address the policy never sees. The request keeps the host name for TLS.
func (p DestinationPolicy) HTTPClient(opts ClientOptions) *http.Client {
	dialer := &net.Dialer{Timeout: opts.DialTimeout, KeepAlive: 30 * time.Second, ControlContext: p.dialControlFor(opts)}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            p.dialUnblocked(dialer.DialContext),
			DisableKeepAlives:      !opts.KeepAlive,
			MaxIdleConns:           100,
			IdleConnTimeout:        90 * time.Second,
			ForceAttemptHTTP2:      opts.HTTP2,
			TLSHandshakeTimeout:    opts.TLSHandshakeTimeout,
			ResponseHeaderTimeout:  opts.ResponseHeaderTimeout,
			MaxResponseHeaderBytes: maxClientResponseHeaderBytes,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.RootCAs},
		},
		Timeout:       opts.Timeout,
		CheckRedirect: p.checkRedirect(opts.MaxRedirects, opts.AdmitRedirect),
	}
}

// dialUnblocked refuses a connection to a blocked host by the name it is dialed
// with, which the dialer's Control hook no longer sees.
func (p DestinationPolicy) dialUnblocked(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	if p.BlockedHost == nil {
		return dial
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if host, _, err := net.SplitHostPort(address); err == nil && p.BlockedHost(host) {
			return nil, &DialBlockedError{Reason: ErrBlockedHost}
		}
		return dial(ctx, network, address)
	}
}

func (p DestinationPolicy) dialControlFor(opts ClientOptions) func(ctx context.Context, network, address string, c syscall.RawConn) error {
	control := p.DialControl()
	return func(ctx context.Context, network, address string, c syscall.RawConn) error {
		if opts.OnlyAddress != "" && address != opts.OnlyAddress {
			return &DialBlockedError{Reason: fmt.Errorf("%s is not the pinned address", address)}
		}
		if err := control(network, address, c); err != nil || opts.AdmitAddress == nil {
			return err
		}
		connected, err := netip.ParseAddrPort(address)
		if err != nil {
			return &DialBlockedError{Reason: err}
		}
		ip := net.IP(connected.Addr().Unmap().AsSlice())
		for _, reached := range []net.IP{ip, TranslatedIPv4(ip)} {
			if reached == nil {
				continue
			}
			if err := opts.AdmitAddress(ctx, reached.String()); err != nil {
				return err
			}
		}
		return nil
	}
}

// ErrTooManyRedirects ends a request that was redirected more often than
// ClientOptions.MaxRedirects allows.
var ErrTooManyRedirects = errors.New("too many redirects")

// checkRedirect limits and checks each redirect before it is dialed. The
// Referer is dropped because it would carry the query of the previous URL,
// which can be a credential such as a presigned link. Headers set for the
// original server, other than those that describe the request itself, do not
// follow a redirect to another host or from https to http.
func (p DestinationPolicy) checkRedirect(limit int, admit func(context.Context, string) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if limit <= 0 {
			return http.ErrUseLastResponse
		}
		if len(via) > limit {
			return ErrTooManyRedirects
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return &DialBlockedError{Reason: fmt.Errorf("redirect to %q scheme refused", req.URL.Scheme)}
		}
		if err := p.ValidateHost(req.URL.Hostname()); err != nil {
			return &DialBlockedError{Reason: err}
		}
		if admit != nil {
			if err := admit(req.Context(), req.URL.Hostname()); err != nil {
				return err
			}
		}
		req.Header.Del("Referer")
		first := via[0].URL
		if req.URL.Host == first.Host && (req.URL.Scheme == "https" || first.Scheme == "http") {
			return nil
		}
		for name := range req.Header {
			switch name {
			case "Accept", "Accept-Encoding", "Content-Type", "Range", "User-Agent":
			default:
				req.Header.Del(name)
			}
		}
		return nil
	}
}

// Request error classes, as RequestErrorClass returns them.
const (
	RequestErrorBlocked    = "blocked_destination"
	RequestErrorDNS        = "dns"
	RequestErrorTLS        = "tls"
	RequestErrorTimeout    = "timeout"
	RequestErrorConnection = "connection"
)

// RequestErrorClass maps the error of a request made by HTTPClient to a class
// that is safe to show the tenant. The error's own text is not: it names the
// address that was dialed and the platform's DNS resolver.
func RequestErrorClass(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var recordErr tls.RecordHeaderError
	var netErr net.Error
	switch {
	case errors.Is(err, ErrDialBlocked):
		return RequestErrorBlocked
	case errors.As(err, &dnsErr):
		return RequestErrorDNS
	case errors.As(err, &certErr), errors.As(err, &unknownAuthority), errors.As(err, &hostnameErr), errors.As(err, &recordErr),
		errors.Is(err, http.ErrSchemeMismatch):
		return RequestErrorTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return RequestErrorTimeout
	case strings.Contains(err.Error(), "tls:"):
		return RequestErrorTLS
	default:
		return RequestErrorConnection
	}
}

// RequestErrorText describes the error of a request made by HTTPClient for the
// tenant that owns the URL. Like the class it names no address or resolver.
func RequestErrorText(err error) string {
	if errors.Is(err, ErrTooManyRedirects) {
		return ErrTooManyRedirects.Error()
	}
	switch RequestErrorClass(err) {
	case RequestErrorBlocked:
		if blocked := (*DialBlockedError)(nil); errors.As(err, &blocked) {
			return "refused by the destination policy: " + blocked.Reason.Error()
		}
		return "refused by the destination policy"
	case RequestErrorDNS:
		return unresolvedHostText
	case RequestErrorTLS:
		return "the TLS handshake failed"
	case RequestErrorTimeout:
		return "no response in time"
	default:
		return "the connection failed"
	}
}
