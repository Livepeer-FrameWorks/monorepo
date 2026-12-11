package noderelay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	testSecret   = "SECRET-VALUE"
	testDeadline = 20 * time.Second
)

// countingListener counts every connection made to it and closes it.
type countingListener struct {
	address, port string
	accepted      chan string
}

func newCountingListener(t *testing.T, address string) *countingListener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatalf("listen on %s: %v", address, err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	l := &countingListener{address: listener.Addr().String(), port: port, accepted: make(chan string, 64)}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			l.accepted <- conn.RemoteAddr().String()
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return l
}

// requireConnections fails unless exactly want connections were made. It makes
// one of its own: connections are accepted in order, so none can still arrive
// from before it.
func (l *countingListener) requireConnections(t *testing.T, want int) {
	t.Helper()
	marker, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = marker.Close() }()
	for got := 0; ; got++ {
		select {
		case remote := <-l.accepted:
			if remote == marker.LocalAddr().String() {
				if got != want {
					t.Fatalf("%s got %d connections, want %d", l.address, got, want)
				}
				return
			}
		case <-time.After(testDeadline):
			t.Fatal("the marker connection was not accepted")
		}
	}
}

// dnsServer is a local DNS server whose answer for every name can be changed.
type dnsServer struct {
	address string
	mu      sync.Mutex
	answer  []netip.Addr
}

func newDNSServer(t *testing.T, raw ...string) *dnsServer {
	t.Helper()
	conn, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &dnsServer{address: conn.LocalAddr().String(), answer: addrs(raw...)}
	go func() {
		buffer := make([]byte, 1500)
		for {
			n, from, readErr := conn.ReadFrom(buffer)
			if readErr != nil {
				return
			}
			if reply := s.reply(buffer[:n]); reply != nil {
				_, _ = conn.WriteTo(reply, from)
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return s
}

func (s *dnsServer) set(raw ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = addrs(raw...)
}

func (s *dnsServer) reply(packet []byte) []byte {
	var request dnsmessage.Message
	if request.Unpack(packet) != nil || len(request.Questions) != 1 {
		return nil
	}
	question := request.Questions[0]
	response := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: request.ID, Response: true, RecursionDesired: true, RecursionAvailable: true},
		Questions: request.Questions,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, address := range s.answer {
		header := dnsmessage.ResourceHeader{Name: question.Name, Type: question.Type, Class: question.Class}
		switch {
		case question.Type == dnsmessage.TypeA && address.Is4():
			response.Answers = append(response.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: address.As4()}})
		case question.Type == dnsmessage.TypeAAAA && address.Is6():
			response.Answers = append(response.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: address.As16()}})
		}
	}
	packed, err := response.Pack()
	if err != nil {
		return nil
	}
	return packed
}

func (s *dnsServer) resolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", s.address)
	}}
}

// loopbackPolicy is the public policy with 127.0.0.1 as its one exception, so
// that a test has an allowed address. ::1 stays forbidden.
func loopbackPolicy() restream.DestinationPolicy {
	policy := publicPolicy()
	policy.AllowedCIDRs = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}}
	return policy
}

// trustTestServer makes client trust server's certificate, which names
// example.com, whatever address the server listens on.
func trustTestServer(client *HTTPClient, server *httptest.Server) {
	client.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	client.transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	client.transport.TLSClientConfig.ServerName = "example.com"
}

func testClient(t *testing.T, resolver *net.Resolver) *HTTPClient {
	t.Helper()
	transport := newTransport(loopbackPolicy(), HTTPTimeouts{}.withDefaults(), resolver)
	t.Cleanup(transport.CloseIdleConnections)
	client := newHTTPClient(transport, defaultReadStall)
	client.plainHTTP = true
	return client
}

func get(t *testing.T, client *HTTPClient, rawURL string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testSecret)
	req.Header.Set("Referer", "http://referer.test/?token="+testSecret)
	resp, err := client.Do(req)
	if err != nil {
		if resp != nil {
			t.Error("an error came with a response")
		}
		requireNoSecret(t, err)
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		requireNoSecret(t, err)
	}
	return string(body), err
}

// requireNoSecret checks everything that err wraps, as callers may log any of it.
func requireNoSecret(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%q", err)} {
		if strings.Contains(text, testSecret) || strings.Contains(text, "token=") {
			t.Errorf("error shows a credential: %s", text)
		}
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		t.Error("error still wraps the request URL")
	}
	switch wrapped := err.(type) { //nolint:errorlint // Walks the tree that errors.Is and errors.As search.
	case interface{ Unwrap() error }:
		requireNoSecret(t, wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range wrapped.Unwrap() {
			requireNoSecret(t, inner)
		}
	}
}

func portOf(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Port()
}

func TestClientsNeverConnectToThisHost(t *testing.T) {
	v4 := newCountingListener(t, "127.0.0.1:0")
	v6 := newCountingListener(t, "[::1]:"+v4.port)
	clients := NewHTTPClients(HTTPTimeouts{})
	for _, privateAllowed := range []bool{false, true} {
		for _, host := range []string{"127.0.0.1", "localhost", "0.0.0.0", "[::1]", "[::]", "[::ffff:127.0.0.1]"} {
			if _, err := get(t, clients.For(privateAllowed), "https://"+host+":"+v4.port+"/?token="+testSecret); !errors.Is(err, restream.ErrDialBlocked) {
				t.Errorf("private %v, %s: %v, want ErrDialBlocked", privateAllowed, host, err)
			}
		}
	}
	v4.requireConnections(t, 0)
	v6.requireConnections(t, 0)
}

// These addresses may lead off this host, so every dial is ended on its real
// socket, right after the check and before anything is sent.
func TestDialerChecksTranslatedAddresses(t *testing.T) {
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 on this host")
	}
	_ = probe.Close()
	errNotSent := errors.New("stopped before connecting")
	for name, policy := range map[string]restream.DestinationPolicy{"public": publicPolicy(), "private": privatePolicy()} {
		for host, allowed := range map[string]bool{
			"64:ff9b::7f00:1": false, "2002:7f00:1::1": false, "64:ff9b::a9fe:a9fe": false, "::127.0.0.1": false,
			"64:ff9b::a00:1": name == "private", "64:ff9b::101:101": true,
		} {
			dialer := newDialer(policy, nil)
			check := dialer.Control
			var checked []error
			dialer.Control = func(network, address string, conn syscall.RawConn) error {
				checked = append(checked, check(network, address, conn))
				return errNotSent
			}
			conn, dialErr := dialer.DialContext(t.Context(), "tcp", net.JoinHostPort(host, "9"))
			if conn != nil {
				_ = conn.Close()
			}
			if !errors.Is(dialErr, errNotSent) || len(checked) != 1 {
				t.Fatalf("%s %s: dial = %v after %d checks", name, host, dialErr, len(checked))
			}
			if (checked[0] == nil) != allowed || (!allowed && !errors.Is(checked[0], restream.ErrDialBlocked)) {
				t.Errorf("%s %s: check = %v, want allowed %v", name, host, checked[0], allowed)
			}
		}
	}
}

func TestOnlyThePrivateClientReachesPrivateAddresses(t *testing.T) {
	address := privateInterfaceAddress(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(address, "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", address, err)
	}
	var connections atomic.Int64
	server := &httptest.Server{Listener: listener, Config: &http.Server{
		ReadHeaderTimeout: testDeadline,
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		},
	}}
	server.StartTLS()
	defer server.Close()

	clients := NewHTTPClients(HTTPTimeouts{})
	trustTestServer(clients.For(true), server)
	if body, getErr := get(t, clients.For(true), server.URL); getErr != nil || body != "media" {
		t.Fatalf("private client = %q, %v", body, getErr)
	}
	// The private client's idle connection is not available to the public one.
	if _, getErr := get(t, clients.For(false), server.URL); !errors.Is(getErr, restream.ErrDialBlocked) {
		t.Fatalf("public client = %v, want ErrDialBlocked", getErr)
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("%d connections, want 1", got)
	}
}

func privateInterfaceAddress(t *testing.T) string {
	t.Helper()
	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range interfaces {
		if network, ok := candidate.(*net.IPNet); ok && network.IP.To4() != nil && network.IP.IsPrivate() {
			return network.IP.String()
		}
	}
	t.Skip("no interface with a private IPv4 address")
	return ""
}

func TestClientPoolsAreSeparate(t *testing.T) {
	clients := NewHTTPClients(HTTPTimeouts{})
	public, private := clients.For(false), clients.For(true)
	if public == private || public.transport == private.transport {
		t.Fatal("the two policies share connections")
	}
	if clients.For(false) != public || clients.For(true) != private {
		t.Fatal("a policy's connections are not reused")
	}
	for name, client := range map[string]*HTTPClient{"public": public, "private": private} {
		if client.transport.Proxy != nil || client.client.Jar != nil || client.client.Timeout != 0 ||
			client.transport.TLSClientConfig.InsecureSkipVerify {
			t.Errorf("the %s client has a proxy, a cookie jar, an overall timeout or no TLS checks", name)
		}
	}
}

// Requests between nodes carry relay grants and media. A plain HTTP origin,
// even one on an allowed address, gets no connection.
func TestClientsRefusePlainHTTP(t *testing.T) {
	address := privateInterfaceAddress(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(address, "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", address, err)
	}
	var connections atomic.Int64
	server := &httptest.Server{Listener: listener, Config: &http.Server{
		ReadHeaderTimeout: testDeadline,
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		},
	}}
	server.Start()
	defer server.Close()

	clients := NewHTTPClients(HTTPTimeouts{})
	for _, privateAllowed := range []bool{false, true} {
		_, getErr := get(t, clients.For(privateAllowed), server.URL+"/?token="+testSecret)
		if !errors.Is(getErr, ErrPlainHTTP) || !errors.Is(getErr, ErrRefused) {
			t.Errorf("private %v: %v, want ErrPlainHTTP", privateAllowed, getErr)
		}
	}
	if got := connections.Load(); got != 0 {
		t.Fatalf("%d connections, want none", got)
	}
}

func TestZeroClientsRefuseRequests(t *testing.T) {
	listener := newCountingListener(t, "127.0.0.1:0")
	var clients HTTPClients
	for _, client := range []*HTTPClient{clients.For(false), clients.For(true), {}} {
		if _, err := get(t, client, "http://"+listener.address+"/"); !errors.Is(err, ErrRefused) {
			t.Errorf("zero client = %v, want ErrRefused", err)
		}
	}
	listener.requireConnections(t, 0)
}

func TestClientChecksEveryAddressOfAName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }))
	defer server.Close()
	port := portOf(t, server.URL)
	forbidden := newCountingListener(t, "[::1]:"+port)
	dns := newDNSServer(t, "::1", "127.0.0.1")
	if body, err := get(t, testClient(t, dns.resolver()), "http://node.test:"+port+"/"); err != nil || body != "media" {
		t.Fatalf("mixed answer = %q, %v", body, err)
	}
	dns.set("::1")
	if _, err := get(t, testClient(t, dns.resolver()), "http://node.test:"+port+"/?token="+testSecret); !errors.Is(err, restream.ErrDialBlocked) {
		t.Fatalf("forbidden answer = %v, want ErrDialBlocked", err)
	}
	forbidden.requireConnections(t, 0)
}

func TestClientChecksTheAnswerUsedToConnect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	port := portOf(t, server.URL)
	forbidden := newCountingListener(t, "[::1]:"+port)
	dns := newDNSServer(t, "127.0.0.1")
	resolver := dns.resolver()

	checked, err := resolver.LookupNetIP(t.Context(), "ip", "node.test")
	if err != nil || len(checked) != 1 || !addressAllowed(loopbackPolicy(), checked[0]) {
		t.Fatalf("first answer = %v, %v", checked, err)
	}
	dns.set("::1")
	if _, getErr := get(t, testClient(t, resolver), "http://node.test:"+port+"/"); !errors.Is(getErr, restream.ErrDialBlocked) {
		t.Fatalf("changed answer = %v, want ErrDialBlocked", getErr)
	}
	forbidden.requireConnections(t, 0)
}

func TestReusedConnectionIsCheckedAgainWhenReplaced(t *testing.T) {
	var connections atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	port := portOf(t, server.URL)
	forbidden := newCountingListener(t, "[::1]:"+port)
	dns := newDNSServer(t, "127.0.0.1")
	client := testClient(t, dns.resolver())
	target := "http://node.test:" + port + "/"

	if _, err := get(t, client, target); err != nil {
		t.Fatal(err)
	}
	dns.set("::1")
	if _, err := get(t, client, target); err != nil {
		t.Fatalf("request on the open connection: %v", err)
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("%d connections, want the first one to be reused", got)
	}
	client.transport.CloseIdleConnections()
	if _, err := get(t, client, target); !errors.Is(err, restream.ErrDialBlocked) {
		t.Fatalf("replaced connection = %v, want ErrDialBlocked", err)
	}
	forbidden.requireConnections(t, 0)
}

// The transport sends a request again on a new connection when the idle one it
// chose turns out to be closed.
func TestAutomaticRetryIsCheckedAgain(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	secondRequest := make(chan struct{})
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		reader := bufio.NewReader(conn)
		if _, readErr := http.ReadRequest(reader); readErr != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nmedia")
		if _, readErr := http.ReadRequest(reader); readErr == nil {
			close(secondRequest)
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	forbidden := newCountingListener(t, "[::1]:"+port)
	dns := newDNSServer(t, "127.0.0.1")
	client := testClient(t, dns.resolver())
	target := "http://node.test:" + port + "/?token=" + testSecret
	if body, getErr := get(t, client, target); getErr != nil || body != "media" {
		t.Fatalf("first request = %q, %v", body, getErr)
	}
	dns.set("::1")
	if _, getErr := get(t, client, target); !errors.Is(getErr, restream.ErrDialBlocked) {
		t.Fatalf("retried request = %v, want ErrDialBlocked", getErr)
	}
	select {
	case <-secondRequest:
	case <-time.After(testDeadline):
		t.Fatal("the second request did not use the open connection first")
	}
	forbidden.requireConnections(t, 0)
}

func TestClientUsesHTTP1(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := testClient(t, nil)
	client.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	client.transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	if protocol, err := get(t, client, server.URL); err != nil || protocol != "HTTP/1.1" {
		t.Fatalf("protocol = %q, %v, want HTTP/1.1", protocol, err)
	}
}

// The client does not use HTTP/2, but refusing redirects does not depend on that.
func TestClientRefusesRedirects(t *testing.T) {
	for _, protocol := range []string{"HTTP", "TLS", "HTTP/2"} {
		secure := protocol != "HTTP"
		for _, status := range []int{
			http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
			http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
		} {
			for _, kind := range []string{"same host", "another host", "unusable"} {
				t.Run(fmt.Sprintf("%s/%d/%s", protocol, status, kind), func(t *testing.T) {
					other := newCountingListener(t, "127.0.0.1:0")
					location := map[string]string{
						"same host": "/followed?token=" + testSecret, "another host": "http://" + other.address + "/?token=" + testSecret,
						"unusable": "http://[" + testSecret,
					}[kind]
					var requests atomic.Int64
					server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests.Add(1)
						if (r.ProtoMajor == 2) != (protocol == "HTTP/2") {
							t.Errorf("request used %s", r.Proto)
						}
						w.Header().Set("Location", location)
						w.WriteHeader(status)
					}))
					server.EnableHTTP2 = secure
					if secure {
						server.StartTLS()
					} else {
						server.Start()
					}
					defer server.Close()
					client := testClient(t, nil)
					client.transport.Protocols.SetHTTP2(protocol == "HTTP/2")
					if secure {
						client.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
						client.transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
					}
					if _, err := get(t, client, server.URL+"/?token="+testSecret); !errors.Is(err, ErrRedirect) {
						t.Errorf("redirect = %v, want ErrRedirect", err)
					}
					if got := requests.Load(); got != 1 {
						t.Errorf("the server got %d requests, want 1", got)
					}
					other.requireConnections(t, 0)
				})
			}
		}
	}
}

func TestClientReturnsOtherStatuses(t *testing.T) {
	for _, status := range []int{http.StatusNotModified, http.StatusUnauthorized, http.StatusNotFound, http.StatusServiceUnavailable} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := testClient(t, nil).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != status {
			t.Errorf("status = %d, want %d", resp.StatusCode, status)
		}
		server.Close()
	}
}

func TestClientChecksCertificates(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	if _, err := get(t, testClient(t, nil), server.URL+"/?token="+testSecret); err == nil {
		t.Error("an unknown certificate was accepted")
	}

	client := testClient(t, newDNSServer(t, "127.0.0.1").resolver())
	client.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	client.transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	if _, err := get(t, client, "https://node.test:"+portOf(t, server.URL)+"/?token="+testSecret); err == nil {
		t.Error("a certificate for another name was accepted")
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("%d requests reached a server without a valid certificate", got)
	}
	if client.transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Error("the client accepts TLS versions before 1.2")
	}
}

const proxyChildTarget = "NODERELAY_TEST_TARGET"

// The proxy settings are read once per process, so they are set for a child.
func TestClientIgnoresProxySettings(t *testing.T) {
	if target := os.Getenv(proxyChildTarget); target != "" {
		client := testClient(t, newDNSServer(t, "127.0.0.1").resolver())
		if body, err := get(t, client, target); err != nil || body != "media" {
			t.Fatalf("request with proxy settings = %q, %v", body, err)
		}
		return
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }))
	defer server.Close()
	proxy := newCountingListener(t, "127.0.0.1:0")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestClientIgnoresProxySettings$", "-test.count=1")
	child.Env = append(os.Environ(), "NO_PROXY=", "no_proxy=", proxyChildTarget+"=http://node.test:"+portOf(t, server.URL)+"/")
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		child.Env = append(child.Env, name+"=http://"+proxy.address)
	}
	if output, err := child.CombinedOutput(); err != nil {
		t.Errorf("child: %v\n%s", err, output)
	}
	proxy.requireConnections(t, 0)
}

func TestClientRefusesUnusableRequests(t *testing.T) {
	listener := newCountingListener(t, "127.0.0.1:0")
	client := testClient(t, nil)
	for _, target := range []string{
		"http://user:" + testSecret + "@" + listener.address + "/", "ftp://" + listener.address + "/",
		"file:///etc/hostname", "http:///a", "//" + listener.address + "/",
	} {
		if _, err := get(t, client, target); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v, want ErrRefused", strings.ReplaceAll(target, testSecret, "x"), err)
		}
	}
	if _, err := client.Do(nil); !errors.Is(err, ErrRefused) { //nolint:bodyclose // A refused request has no response.
		t.Errorf("nil request = %v, want ErrRefused", err)
	}
	listener.requireConnections(t, 0)
}

func TestClientErrorsHideWhatThePeerSends(t *testing.T) {
	for name, reply := range map[string]string{
		"status line":     testSecret + " token=" + testSecret + "\r\n\r\n",
		"status code":     "HTTP/1.1 " + testSecret + "\r\n\r\n",
		"header":          "HTTP/1.1 200 OK\r\n" + testSecret + "\r\n\r\n",
		"content length":  "HTTP/1.1 200 OK\r\nContent-Length: " + testSecret + "\r\n\r\n",
		"transfer coding": "HTTP/1.1 200 OK\r\nTransfer-Encoding: " + testSecret + "\r\n\r\n",
		"chunk":           "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + testSecret + "\r\n",
		"trailer":         "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n" + testSecret + "\r\n\r\n",
		"short body":      "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nmedia",
		"closed at once":  "",
		"several lengths": "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			go func() {
				for {
					conn, acceptErr := listener.Accept()
					if acceptErr != nil {
						return
					}
					if _, readErr := http.ReadRequest(bufio.NewReader(conn)); readErr == nil {
						_, _ = io.WriteString(conn, reply)
					}
					_ = conn.Close()
				}
			}()
			if _, getErr := get(t, testClient(t, nil), "http://"+listener.Addr().String()+"/?token="+testSecret); getErr == nil {
				t.Error("the reply was accepted")
			} else if name == "short body" && !errors.Is(getErr, io.ErrUnexpectedEOF) {
				t.Errorf("short body = %v, want io.ErrUnexpectedEOF", getErr)
			}
		})
	}
}

func TestClientKeepsNoCredentials(t *testing.T) {
	var second http.Header
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			second = r.Header.Clone()
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: testSecret, Secure: true, HttpOnly: true})
	}))
	defer server.Close()
	client := testClient(t, nil)
	client.transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	client.transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
	if _, err := get(t, client, server.URL+"/?token="+testSecret); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	for _, name := range []string{"Authorization", "Cookie", "Referer"} {
		if value := second.Get(name); value != "" {
			t.Errorf("the next request has %s", name)
		}
	}
}

func TestLongDownloadIsNotCutOff(t *testing.T) {
	const pieces, stall = 12, 200 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for range pieces {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(stall / 8)
		}
	}))
	defer server.Close()
	client := testClient(t, nil)
	client.readStall = stall
	if body, err := get(t, client, server.URL); err != nil || len(body) != pieces {
		t.Fatalf("download = %d bytes, %v", len(body), err)
	}
}

func TestStalledDownloadIsEnded(t *testing.T) {
	released := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "x")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(released)
	}))
	defer server.Close()
	client := testClient(t, nil)
	client.readStall = 50 * time.Millisecond
	if body, err := get(t, client, server.URL+"/?token="+testSecret); body != "x" || !errors.Is(err, ErrStalled) {
		t.Fatalf("stalled download = %q, %v, want ErrStalled", body, err)
	}
	select {
	case <-released:
	case <-time.After(testDeadline):
		t.Fatal("the stalled connection stayed open")
	}
}

// Only time spent waiting for the peer counts, not time between reads.
func TestSlowReaderIsNotAStall(t *testing.T) {
	// The size is more than the socket buffers hold, so later reads need the connection.
	const stall, size = 250 * time.Millisecond, 32 << 20
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, size)) }))
	defer server.Close()
	client := testClient(t, nil)
	client.readStall = stall
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, readErr := io.ReadFull(resp.Body, make([]byte, 1)); readErr != nil {
		t.Fatal(readErr)
	}
	time.Sleep(stall * 2)
	if n, readErr := io.Copy(io.Discard, resp.Body); readErr != nil || n != size-1 {
		t.Fatalf("read %d more bytes, %v, want %d", n, readErr, size-1)
	}
}

func TestResponseHeadersAreBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	transport := newTransport(loopbackPolicy(), HTTPTimeouts{ResponseHeader: 50 * time.Millisecond}.withDefaults(), nil)
	client := newHTTPClient(transport, defaultReadStall)
	client.plainHTTP = true
	_, err := get(t, client, server.URL+"/?token="+testSecret)
	var timeout interface{ Timeout() bool }
	if !errors.As(err, &timeout) || !timeout.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late headers = %v, want the client's own timeout", err)
	}
}

func TestCallerCancelsRequestAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/body" {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	for _, path := range []string{"/headers", "/body"} {
		ctx, cancelWith := context.WithCancelCause(t.Context())
		cancel := func() { cancelWith(errors.New("canceled for " + testSecret)) }
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path+"?token="+testSecret, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if path == "/headers" {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
		resp, err := testClient(t, nil).Do(req)
		if err == nil {
			time.AfterFunc(20*time.Millisecond, cancel)
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v, want context.Canceled", path, err)
		}
		requireNoSecret(t, err)
		cancel()
	}
}
