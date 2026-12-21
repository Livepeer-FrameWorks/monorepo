package knowledge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// renderProxy is the HTTP proxy the headless browser makes all its connections
// through. The browser resolves and dials names itself, for more kinds of
// request than the DevTools interception sees (WebSocket, EventSource, worker
// scripts), so checking URLs alone does not decide where it connects. The
// proxy applies the crawler's destination policy to the address of every
// connection instead. It listens on loopback only.
type renderProxy struct {
	addr      string
	server    *http.Server
	transport *http.Transport
}

func startRenderProxy() (*renderProxy, error) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for the render proxy: %w", err)
	}
	p := &renderProxy{addr: listener.Addr().String(), transport: NewSSRFSafeTransport()}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		// Without the proxy the browser has no route out, so a failed accept loop
		// ends the open connections too instead of leaving renders waiting.
		if serveErr := p.server.Serve(listener); !errors.Is(serveErr, http.ErrServerClosed) {
			p.close()
		}
	}()
	return p, nil
}

func (p *renderProxy) close() {
	_ = p.server.Close()
	p.transport.CloseIdleConnections()
}

func (p *renderProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "not a proxy request", http.StatusBadRequest)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Connection")
	out.Header.Del("Proxy-Authorization")
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "destination refused or unreachable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		// The status is already sent: only a broken connection tells the browser
		// that the body is incomplete.
		panic(http.ErrAbortHandler)
	}
}

func (p *renderProxy) tunnel(w http.ResponseWriter, r *http.Request) {
	upstream, err := dialCrawlAddress(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, "destination refused or unreachable", http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.Close() }()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "tunnel failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = client.Close() }()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan error, 2)
	go func() {
		_, copyErr := io.Copy(upstream, buffered)
		done <- errors.Join(copyErr, closeWrite(upstream))
	}()
	go func() {
		_, copyErr := io.Copy(client, upstream)
		done <- errors.Join(copyErr, closeWrite(client))
	}()
	// One finished direction leaves the other open; a failed one ends both.
	if err := <-done; err == nil {
		<-done
	}
}

func closeWrite(c net.Conn) error {
	if half, ok := c.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Close()
}
