package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// mistMediaRequest is what MistController passes on to its HTTP output.
type mistMediaRequest struct {
	token string
	path  string
	// mistPath is the X-Mst-Path header with the token's path added to it.
	mistPath string
}

// parseMistRequest reads a request target as MistController does: it splits it
// at the first question mark, decodes the path once, and compares the result
// without cleaning it. The token is everything up to the next slash, and can be
// empty.
func parseMistRequest(r *http.Request) (path string, media mistMediaRequest, isMedia bool) {
	target, _, _ := strings.Cut(r.RequestURI, "?")
	path, err := url.PathUnescape(target)
	if err != nil {
		return target, mistMediaRequest{}, false
	}
	rest, ok := strings.CutPrefix(path, "/http/")
	if !ok {
		return path, mistMediaRequest{}, false
	}
	token, _, ok := strings.Cut(rest, "/")
	if !ok {
		return path, mistMediaRequest{}, false
	}
	return path, mistMediaRequest{
		token:    token,
		path:     rest[len(token):],
		mistPath: r.Header.Get("X-Mst-Path") + "/http/" + token,
	}, true
}

type mistSources struct {
	HLS  string `json:"hls"`
	WS   string `json:"ws"`
	RTMP string `json:"rtmp"`
}

// serveMistSources answers requests for stream details as MistOutHTTP does, with
// source addresses from the same headers. Its HTTP and WebSocket sources are
// below mistPath, which is relative to the Host unless it is a full address.
// Those of other protocols use the Host.
func serveMistSources(w http.ResponseWriter, r *http.Request, media mistMediaRequest) {
	if !strings.HasPrefix(media.path, "/json_") {
		_, _ = fmt.Fprintf(w, "media %s %s", r.Method, media.path)
		return
	}
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
	}
	base := &url.URL{Scheme: scheme, Host: r.Host}
	base, err := base.Parse(media.mistPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	socket := *base
	socket.Scheme = strings.Replace(base.Scheme, "http", "ws", 1)
	sources := mistSources{
		HLS:  base.JoinPath("hls", "live", "index.m3u8").String(),
		WS:   socket.JoinPath("live.mp4").String(),
		RTMP: "rtmp://" + (&url.URL{Host: r.Host}).Hostname() + "/play/live",
	}
	if websocket.IsWebSocketUpgrade(r) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = ws.WriteJSON(sources)
		_ = ws.Close()
		return
	}
	_ = json.NewEncoder(w).Encode(sources)
}

func (m *loginMist) last(t *testing.T) mistRequest {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.received) == 0 {
		t.Fatal("Mist got no request")
	}
	return m.received[len(m.received)-1]
}

func (m *loginMist) receivedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.received)
}

// adminRoutes serves the proxy for this Mist behind the checks that it has in
// production, for an operator with a valid session.
func (m *loginMist) adminRoutes(t *testing.T) *gin.Engine {
	t.Helper()
	withFakeSessionValidator(t, func(context.Context, string) (*ipcpb.EdgeMistAdminSessionResponse, error) {
		return &ipcpb.EdgeMistAdminSessionResponse{Valid: true, ExpiresAt: time.Now().Add(time.Minute).Unix()}, nil
	})
	gin.SetMode(gin.TestMode)
	adminLogger := logging.NewLogger()
	proxy := MistAdminProxy(m.URL, func() mist.ClientConfig {
		return mist.ClientConfig{Username: adminTestUser, Password: adminTestPassword}
	}, adminLogger)
	r := gin.New()
	for _, route := range []string{"/_mist", "/_mist/*proxy"} {
		r.Any(route, RequireMistAdmin(adminLogger), RequireMistAdminOrigin(), proxy)
	}
	return r
}

func (m *loginMist) adminServer(t *testing.T, configure func(*http.Server)) *httptest.Server {
	t.Helper()
	front := httptest.NewUnstartedServer(m.adminRoutes(t))
	if configure != nil {
		configure(front.Config)
	}
	front.Start()
	t.Cleanup(front.Close)
	return front
}

type adminResponse struct {
	StatusCode int
	Header     http.Header
}

// adminDo sends a request as the admin page does, and returns the response and
// its body.
func adminDo(t *testing.T, front *httptest.Server, method, target, host, body string, headers http.Header) (adminResponse, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, front.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header = adminHeaders(host, headers)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return adminResponse{StatusCode: resp.StatusCode, Header: resp.Header}, string(content)
}

func adminHeaders(host string, extra http.Header) http.Header {
	headers := extra.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	headers.Set("Origin", "https://"+host)
	headers.Set("Cookie", MistAdminCookieName+"=operator-session")
	return headers
}

func adminDial(t *testing.T, front *httptest.Server, target, host string, extra http.Header) *websocket.Conn {
	t.Helper()
	headers := adminHeaders(host, extra)
	headers.Set("Host", host)
	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(front.URL, "http")+target, headers)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The player plays what Mist's stream details list, so those have to be
// addresses of this edge that lead back to the proxy. Nothing that a browser
// sends changes them.
func TestMistAdminProxyMediaAddresses(t *testing.T) {
	const details = "/_mist/http/LSP_1/json_live.js?inclzero=1"
	spoofed := http.Header{
		"X-Mst-Path":        {"https://other.test/a", "https://other.test/b"},
		"X-Forwarded-Host":  {"other.test"},
		"X-Forwarded-Proto": {"gopher"},
		"X-Forwarded-For":   {"203.0.113.1"},
		"X-Real-Ip":         {"203.0.113.1"},
		"Forwarded":         {"host=other.test;proto=gopher"},
	}
	named := spoofed.Clone()
	named.Set("Connection", "X-Mst-Path")
	for name, tc := range map[string]struct {
		publicURL, host string
		headers         http.Header
		address         string
	}{
		"own host":               {"https://edge.test/view", "edge.test", nil, "edge.test"},
		"own host with its port": {"https://edge.test/view", "edge.test:443", nil, "edge.test"},
		"another public port":    {"https://edge.test:8443/view/", "edge.test:8443", nil, "edge.test:8443"},
		"headers of the browser": {"https://edge.test/view", "edge.test", spoofed, "edge.test"},
		"header to be removed":   {"https://edge.test/view", "edge.test", named, "edge.test"},
		"another host":           {"https://edge.test/view", "other.test", spoofed, "edge.test"},
		"another port":           {"https://edge.test/view", "edge.test:8443", spoofed, "edge.test"},
	} {
		t.Run(name, func(t *testing.T) {
			appconfigtest.Setenv(t, "EDGE_PUBLIC_URL", tc.publicURL)
			m := newLoginMist(t)
			front := m.adminServer(t, nil)
			want := mistSources{
				HLS:  "https://" + tc.address + "/_mist/http/LSP_1/hls/live/index.m3u8",
				WS:   "wss://" + tc.address + "/_mist/http/LSP_1/live.mp4",
				RTMP: "rtmp://edge.test/play/live",
			}

			_, body := adminDo(t, front, http.MethodGet, details, tc.host, "", tc.headers)
			var got mistSources
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("stream details %q: %v", body, err)
			}
			if got != want {
				t.Errorf("sources in the stream details =\n%+v, want\n%+v", got, want)
			}
			received := m.last(t)
			if values := received.header.Values("X-Mst-Path"); len(values) != 1 || values[0] != "https://"+tc.address+"/_mist" {
				t.Errorf("X-Mst-Path = %q", values)
			}
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip", "Cookie"} {
				if value := received.header.Get(name); value != "" {
					t.Errorf("%s = %q, want none", name, value)
				}
			}

			socketHeaders := tc.headers.Clone()
			socketHeaders.Del("Connection") // the dialer sets its own
			var overSocket mistSources
			if err := adminDial(t, front, details, tc.host, socketHeaders).ReadJSON(&overSocket); err != nil {
				t.Fatal(err)
			}
			if overSocket != want {
				t.Errorf("sources over the WebSocket =\n%+v, want\n%+v", overSocket, want)
			}

			source, err := url.Parse(got.HLS)
			if err != nil {
				t.Fatal(err)
			}
			resp, media := adminDo(t, front, http.MethodGet, source.RequestURI(), tc.host, "", nil)
			if resp.StatusCode != http.StatusOK || media != "media GET /hls/live/index.m3u8" {
				t.Errorf("the HLS source answered %d %q", resp.StatusCode, media)
			}
		})
	}
}

// A browser's X-Mst-Path never reaches Mist, whatever the request is for and
// whether or not the edge has a usable public address.
func TestMistAdminProxyNeverForwardsTheBrowsersMistPath(t *testing.T) {
	for publicURL, want := range map[string]string{
		"https://edge.test/view": "https://edge.test/_mist",
		"edge.test/view":         "",
		"https:///view":          "",
		"ftp://edge.test/view":   "",
	} {
		appconfigtest.Setenv(t, "EDGE_PUBLIC_URL", publicURL)
		m := newLoginMist(t)
		front := m.adminServer(t, nil)
		for _, target := range []string{"/_mist/", "/_mist/api2", "/_mist/http/LSP_1/json_live.js"} {
			adminDo(t, front, http.MethodGet, target, "edge.test", "", http.Header{"X-Mst-Path": {"https://other.test"}})
			if got := strings.Join(m.last(t).header.Values("X-Mst-Path"), ", "); got != want {
				t.Errorf("EDGE_PUBLIC_URL %q, %s: X-Mst-Path = %q, want %q", publicURL, target, got, want)
			}
		}
	}
}

// Mist's HTTP output gets media requests with their headers, so they never
// carry Mist's login. Every other request does, also when Mist asks for it
// first. Which is which follows from the path as Mist reads it.
func TestMistAdminProxyLogsInExceptForMedia(t *testing.T) {
	for target, media := range map[string]bool{
		"/http/LSP_1/json_live.js":       true,
		"/http/LSP_1/":                   true,
		"/http/LSP_1//api2":              true,
		"/http/LSP_1/api2":               true,
		"/http/LSP_1/../../api2":         true,
		"/http/LSP_1/%2e%2e/%2E%2E/api2": true,
		"/http/../api2":                  true,
		"/http/./api":                    true,
		"/http%2FLSP_1%2fapi2":           true,
		"/%68ttp/LSP_1/api2":             true,
		"/http/LSP%252F1/api2":           true,
		"/http/%00/api2":                 true,
		"/http/%20/live%2Bx/index.m3u8":  true,
		"/http/%23/api2":                 true,

		"/":                         false,
		"/main.js":                  false,
		"/api":                      false,
		"/api2":                     false,
		"/api2/http/LSP_1/x":        false,
		"/api/../http/LSP_1/x":      false,
		"/./http/LSP_1/x":           false,
		"/%2e/http/LSP_1/x":         false,
		"//http/LSP_1/x":            false,
		"/%2Fhttp/LSP_1/x":          false,
		"/_mist/http/LSP_1/x":       false,
		"/HTTP/LSP_1/x":             false,
		"/Http/LSP_1/x":             false,
		"/http":                     false,
		"/http/":                    false,
		"/http/LSP_1":               false,
		"/http/LSP_1%252Fx":         false,
		"/http%252FLSP_1/x":         false,
		"/https/LSP_1/x":            false,
		"/%20/http/LSP_1/x":         false,
		"/ws/stream/http/LSP_1/x":   false,
		"/metrics.json/http/LSP_1/": false,
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			t.Run(method+" "+target, func(t *testing.T) {
				m := newLoginMist(t)
				front := m.adminServer(t, nil)
				body := ""
				if method == http.MethodPost {
					body = `{"made_up":1}`
				}
				for attempt := range 2 {
					before := m.receivedCount()
					resp, content := adminDo(t, front, method, "/_mist"+target, "edge.test", body, http.Header{"Authorization": {"Bearer platform-token"}})
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("status = %d: %s", resp.StatusCode, content)
					}
					received := m.last(t)
					if received.media != media {
						t.Fatalf("Mist treats %q as media: %t, want %t", received.path, received.media, media)
					}
					authorization := received.header.Values("Authorization")
					if media {
						if len(authorization) != 0 {
							t.Fatalf("Authorization of a media request has %d values, want none", len(authorization))
						}
						continue
					}
					if len(authorization) != 1 || !strings.HasPrefix(authorization[0], "json {") {
						t.Fatalf("Authorization of an API request is not one Mist login (%d values)", len(authorization))
					}
					// The first request follows Mist's challenge, which the second already answers.
					if sent, want := m.receivedCount()-before, 2-attempt; sent != want {
						t.Errorf("request %d was sent %d times, want %d", attempt, sent, want)
					}
					if _, ran := m.state(); len(ran) != attempt+1 {
						t.Errorf("after request %d Mist ran %q", attempt, ran)
					}
				}
			})
		}
	}
}

// Mist can have an empty token, and so take a path with one for media, or else
// for an API request. The admin page never uses such a path.
func TestMistAdminProxyRefusesAnEmptyMediaToken(t *testing.T) {
	m := newLoginMist(t)
	front := m.adminServer(t, nil)
	for _, target := range []string{"/http//live.m3u8", "/http//", "/http/%2Flive.m3u8", "/http%2F%2Fapi2"} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			if resp, _ := adminDo(t, front, method, "/_mist"+target, "edge.test", "", nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: status = %d, want %d", method, target, resp.StatusCode, http.StatusNotFound)
			}
		}
	}
	if got := m.receivedCount(); got != 0 {
		t.Errorf("Mist got %d requests, want none", got)
	}
}

func TestMistAdminProxyMediaWebSocketHasNoLogin(t *testing.T) {
	m := newLoginMist(t)
	front := m.adminServer(t, nil)
	for range 2 {
		var sources mistSources
		if err := adminDial(t, front, "/_mist/http/LSP_1/json_live.js", "edge.test", nil).ReadJSON(&sources); err != nil {
			t.Fatal(err)
		}
		received := m.last(t)
		if !received.media || received.header.Get("Upgrade") == "" {
			t.Fatalf("Mist got %q, media %t, upgrade %q", received.path, received.media, received.header.Get("Upgrade"))
		}
		if len(received.header.Values("Authorization")) != 0 {
			t.Fatal("a media WebSocket carries Authorization")
		}
		// API WebSockets in between still log in.
		_, frame, err := adminDial(t, front, "/_mist/ws?logs=10", "edge.test", nil).ReadMessage()
		if err != nil || string(frame) != `["auth", true]` {
			t.Fatalf("first frame = %q, %v", frame, err)
		}
	}
}

// A media response can look like a login challenge. It goes to the browser
// without the header, is not followed, and leaves the saved challenge as it is.
func TestMistAdminProxyMediaResponseKeepsTheSavedChallenge(t *testing.T) {
	m := newLoginMist(t)
	front := m.adminServer(t, nil)
	m.serveMedia = func(w http.ResponseWriter, _ *http.Request, _ mistMediaRequest) {
		w.Header().Set("WWW-Authenticate", `json {"challenge":"media-challenge","status":"CHALL"}`)
		w.Header().Set("Set-Cookie", "mist_sid=abc")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "Token expired")
	}
	command := func() (sent int) {
		before := m.receivedCount()
		if resp, content := adminDo(t, front, http.MethodPost, "/_mist/api2", "edge.test", "{}", nil); resp.StatusCode != http.StatusOK || !strings.Contains(content, `"OK"`) {
			t.Fatalf("command answered %d %s", resp.StatusCode, content)
		}
		return m.receivedCount() - before
	}
	if sent := command(); sent != 2 {
		t.Fatalf("the first command was sent %d times, want 2", sent)
	}
	before := m.receivedCount()
	resp, content := adminDo(t, front, http.MethodPost, "/_mist/http/LSP_1/whep/live", "edge.test", "offer", nil)
	if resp.StatusCode != http.StatusForbidden || content != "Token expired" {
		t.Errorf("media answered %d %q", resp.StatusCode, content)
	}
	if len(resp.Header.Values("WWW-Authenticate")) != 0 || len(resp.Header.Values("Set-Cookie")) != 0 {
		t.Errorf("media response headers = %v", resp.Header)
	}
	if sent := m.receivedCount() - before; sent != 1 {
		t.Errorf("the media request was sent %d times, want 1", sent)
	}
	if sent := command(); sent != 1 {
		t.Errorf("a command after the media response was sent %d times, want 1", sent)
	}
}

// Mist takes a media path for an API request while it has no tokens. Without a
// login it does not run a command in it.
func TestMistAdminProxyMediaPathRunsNoCommandWithoutTokens(t *testing.T) {
	m := newLoginMist(t)
	m.noTokens = true
	front := m.adminServer(t, nil)
	adminDo(t, front, http.MethodPost, "/_mist/api2", "edge.test", `{"first":1}`, nil)
	adminDo(t, front, http.MethodPost, "/_mist/http/LSP_1/api2", "edge.test", `{"second":2}`, http.Header{"Content-Type": {"application/json"}})
	if _, ran := m.state(); len(ran) != 1 || !strings.Contains(ran[0], "first") {
		t.Errorf("Mist ran %q, want only the first command", ran)
	}
}

const adminTestTimeout = 200 * time.Millisecond

func withTimeouts(server *http.Server) {
	server.ReadTimeout, server.WriteTimeout = adminTestTimeout, adminTestTimeout
}

// streamParts writes parts for several times the listener's timeout, and each
// one only after the client got the one before.
func streamParts(w http.ResponseWriter, r *http.Request, next <-chan struct{}) {
	for range 6 {
		select {
		case <-next:
		case <-r.Context().Done():
			return
		}
		if _, err := io.WriteString(w, "part"); err != nil {
			return
		}
		if http.NewResponseController(w).Flush() != nil {
			return
		}
	}
}

func readParts(body io.Reader, next chan<- struct{}) (parts int, err error) {
	part := make([]byte, len("part"))
	for parts < 6 {
		time.Sleep(adminTestTimeout / 2)
		next <- struct{}{}
		if _, err = io.ReadFull(body, part); err != nil {
			return parts, err
		}
		parts++
	}
	_, err = io.Copy(io.Discard, body)
	return parts, err
}

func TestMistAdminProxyMediaOutlivesTheWriteTimeout(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			m := newLoginMist(t)
			next := make(chan struct{}, 8)
			m.serveMedia = func(w http.ResponseWriter, r *http.Request, _ mistMediaRequest) { streamParts(w, r, next) }
			front := m.adminServer(t, withTimeouts)
			req, err := http.NewRequestWithContext(t.Context(), method, front.URL+"/_mist/http/LSP_1/live.mp4", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			req.Host, req.Header = "edge.test", adminHeaders("edge.test", nil)
			next <- struct{}{} // the response starts with its first part
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if parts, err := readParts(resp.Body, next); err != nil {
				t.Fatalf("media stopped after %d of 6 parts: %v", parts, err)
			}
		})
	}
}

// Only media gets more time: an API response still has to fit the listener's
// timeout.
func TestMistAdminProxyAPIResponseKeepsTheWriteTimeout(t *testing.T) {
	m := newLoginMist(t)
	next := make(chan struct{}, 8)
	m.fail = func(w http.ResponseWriter) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*adminTestTimeout)
		defer cancel()
		streamParts(w, (&http.Request{}).WithContext(ctx), next)
		return true
	}
	front := m.adminServer(t, withTimeouts)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+"/_mist/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host, req.Header = "edge.test", adminHeaders("edge.test", nil)
	next <- struct{}{}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if parts, err := readParts(resp.Body, next); err == nil {
		t.Fatalf("got all %d parts after the write timeout", parts)
	}
}

func TestMistAdminProxyMediaWebSocketOutlivesTheWriteTimeout(t *testing.T) {
	m := newLoginMist(t)
	m.serveMedia = func(w http.ResponseWriter, r *http.Request, _ mistMediaRequest) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			kind, message, err := ws.ReadMessage()
			if err != nil || ws.WriteMessage(kind, message) != nil {
				return
			}
		}
	}
	conn := adminDial(t, m.adminServer(t, withTimeouts), "/_mist/http/LSP_1/live.mp4", "edge.test", nil)
	for i := range 6 {
		sent := fmt.Sprint("frame ", i)
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte(sent)); err != nil {
			t.Fatal(err)
		}
		if _, got, err := conn.ReadMessage(); err != nil || string(got) != sent {
			t.Fatalf("frame %d came back as %q, %v", i, got, err)
		}
		time.Sleep(adminTestTimeout / 2)
	}
}

// A media response has no time limit, but a client that stops reading it is
// dropped. The listener has no timeout here, so only the proxy's own deadline
// can end the response.
func TestMistAdminProxyDropsAMediaClientThatStopsReading(t *testing.T) {
	previous := mistAdminMediaStallTimeout
	mistAdminMediaStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { mistAdminMediaStallTimeout = previous })

	m := newLoginMist(t)
	dropped := make(chan struct{})
	m.serveMedia = func(w http.ResponseWriter, _ *http.Request, _ mistMediaRequest) {
		defer close(dropped)
		chunk := bytes.Repeat([]byte{'x'}, 256<<10)
		for range 1024 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	front := m.adminServer(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL+"/_mist/http/LSP_1/live.mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host, req.Header = "edge.test", adminHeaders("edge.test", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	select {
	case <-dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy still sends media to a client that stopped reading")
	}
}
