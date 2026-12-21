package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const (
	adminTestUser      = "frameworks"
	adminTestPassword  = "made-up-admin-password"
	adminTestChallenge = "made-up-admin-challenge"
)

type adminConnKey struct{}

// loginMist handles logins as MistController does: it authorizes a connection
// once a request on it has a valid Authorization header, refuses a request with
// an invalid one before it runs, and answers a request without one with a
// challenge, or over a WebSocket with a request to log in.
type loginMist struct {
	*httptest.Server

	mu         sync.Mutex
	open       bool
	challenge  string
	authorized map[net.Conn]bool
	requests   int
	ran        []string
	fail       func(w http.ResponseWriter) bool

	// Like MistController, loginMist takes a media path for an API request
	// while it has no tokens.
	noTokens   bool
	received   []mistRequest
	serveMedia func(w http.ResponseWriter, r *http.Request, media mistMediaRequest)
	holdWS     bool // keep a control WebSocket open instead of closing it
}

// mistRequest is a request as it arrives at Mist.
type mistRequest struct {
	path   string
	media  bool
	host   string
	header http.Header
}

func newLoginMist(t *testing.T) *loginMist {
	t.Helper()
	m := &loginMist{challenge: adminTestChallenge, authorized: map[net.Conn]bool{}}
	m.Server = httptest.NewUnstartedServer(http.HandlerFunc(m.serve))
	m.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, adminConnKey{}, conn)
	}
	m.Start()
	t.Cleanup(m.Close)
	return m
}

func (m *loginMist) serve(w http.ResponseWriter, r *http.Request) {
	path, media, isMedia := parseMistRequest(r)
	m.mu.Lock()
	isMedia = isMedia && !m.noTokens
	m.received = append(m.received, mistRequest{path: path, media: isMedia, host: r.Host, header: r.Header.Clone()})
	serveMedia := m.serveMedia
	m.mu.Unlock()
	if isMedia {
		if serveMedia == nil {
			serveMedia = serveMistSources
		}
		serveMedia(w, r, media)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests++
	body, _ := io.ReadAll(r.Body)
	conn, _ := r.Context().Value(adminConnKey{}).(net.Conn)
	authorized := m.open || m.authorized[conn]
	if header, ok := strings.CutPrefix(r.Header.Get("Authorization"), "json "); ok && !authorized {
		var login struct{ Username, Password string }
		_ = json.Unmarshal([]byte(header), &login)
		if login.Username == adminTestUser && login.Password == mist.ControllerPasswordHash(adminTestPassword, m.challenge) {
			m.authorized[conn], authorized = true, true
		} else {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`json {"challenge":%q,"status":"CHALL"}`, m.challenge))
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Please login first or provide a valid token authentication.")
			return
		}
	}
	if r.URL.Path == "/ws" && m.holdWS {
		m.mu.Unlock()
		serveIdleWebSocket(w, r)
		m.mu.Lock()
		return
	}
	if r.URL.Path == "/ws" {
		// Like Mist, this does not check the Origin.
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = ws.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `["auth", %t]`, authorized))
		_ = ws.Close()
		return
	}
	if !authorized {
		_, _ = fmt.Fprintf(w, `{"authorize":{"challenge":%q,"status":"CHALL"}}`, m.challenge)
		return
	}
	m.ran = append(m.ran, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	if m.fail != nil && m.fail(w) {
		return
	}
	_, _ = io.WriteString(w, `{"authorize":{"status":"OK"}}`)
}

func (m *loginMist) set(change func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change()
}

func (m *loginMist) state() (requests int, ran []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests, append([]string(nil), m.ran...)
}

// adminFront serves the proxy for this Mist. Its logs go to the returned buffer.
func (m *loginMist) adminFront(t *testing.T, password string) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	proxyLogger := logging.NewLogger()
	logs := &bytes.Buffer{}
	proxyLogger.SetOutput(logs)
	proxyLogger.SetLevel(logging.DebugLevel)
	proxy := MistAdminProxy(m.URL, func() mist.ClientConfig {
		return mist.ClientConfig{Username: adminTestUser, Password: password}
	}, proxyLogger)
	r := gin.New()
	r.Any("/_mist", proxy)
	r.Any("/_mist/*proxy", proxy)
	front := httptest.NewServer(r)
	t.Cleanup(front.Close)
	return front, logs
}

// adminPost sends a command and returns the status and everything the browser
// gets to see.
func adminPost(t *testing.T, front *httptest.Server, body string) (status int, visible string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, front.URL+"/_mist/api2", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var headers strings.Builder
	_ = resp.Header.Write(&headers)
	return resp.StatusCode, headers.String() + string(content)
}

func assertNoLogin(t *testing.T, visible string) {
	t.Helper()
	for _, private := range []string{
		adminTestPassword, adminTestChallenge, "WWW-Authenticate", "Www-Authenticate", "CHALL",
		mist.ControllerPasswordHash(adminTestPassword, adminTestChallenge),
		mist.ControllerPasswordHash("wrong", adminTestChallenge),
	} {
		if strings.Contains(visible, private) {
			t.Errorf("%q is visible in:\n%s", private, visible)
		}
	}
}

func TestMistAdminProxyLogsInForCommands(t *testing.T) {
	m := newLoginMist(t)
	front, logs := m.adminFront(t, adminTestPassword)
	for i := range 3 {
		if i == 2 {
			// The next day, and on a new connection.
			m.set(func() { m.challenge, m.authorized = "another-challenge", map[net.Conn]bool{} })
		}
		body := fmt.Sprintf(`{"made_up_command":%d}`, i)
		status, visible := adminPost(t, front, body)
		if status != http.StatusOK || !strings.Contains(visible, `"OK"`) {
			t.Fatalf("command %d: status %d\n%s", i, status, visible)
		}
		assertNoLogin(t, visible)
		_, ran := m.state()
		if len(ran) != i+1 || ran[i] != "POST /api2 "+body {
			t.Fatalf("after command %d Mist ran %q", i, ran)
		}
	}
	assertNoLogin(t, logs.String())
}

func TestMistAdminProxyLogsInForWebSockets(t *testing.T) {
	m := newLoginMist(t)
	front, _ := m.adminFront(t, adminTestPassword)
	for range 2 {
		conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(front.URL, "http")+"/_mist/ws?logs=10", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		_, frame, err := conn.ReadMessage()
		_ = conn.Close()
		if err != nil || string(frame) != `["auth", true]` {
			t.Fatalf("first frame = %q, %v", frame, err)
		}
	}
}

func TestMistAdminProxyWorksWithoutAChallenge(t *testing.T) {
	m := newLoginMist(t)
	m.open = true
	front, _ := m.adminFront(t, adminTestPassword)
	if status, visible := adminPost(t, front, `{"first":1}`); status != http.StatusOK {
		t.Fatalf("status %d\n%s", status, visible)
	}
	if requests, _ := m.state(); requests != 1 {
		t.Fatalf("Mist got %d requests, want 1", requests)
	}
	// Mist starts asking for a login while the proxy keeps running.
	m.set(func() { m.open = false })
	if status, visible := adminPost(t, front, `{"second":2}`); status != http.StatusOK || !strings.Contains(visible, `"OK"`) {
		t.Fatalf("status %d\n%s", status, visible)
	}
	if _, ran := m.state(); len(ran) != 2 {
		t.Fatalf("Mist ran %q", ran)
	}
}

func TestMistAdminProxyStopsOnWrongCredentials(t *testing.T) {
	m := newLoginMist(t)
	front, logs := m.adminFront(t, "wrong")
	status, visible := adminPost(t, front, `{"command":1}`)
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", status, http.StatusBadGateway)
	}
	assertNoLogin(t, visible)
	assertNoLogin(t, logs.String())
	if requests, ran := m.state(); requests > 3 || len(ran) != 0 {
		t.Errorf("Mist got %d requests and ran %q", requests, ran)
	}
}

// A request that Mist may have run must not be sent again, whether the
// connection was new or had been used before, and also when Mist refuses it.
func TestMistAdminProxyDoesNotResendARequestThatMayHaveRun(t *testing.T) {
	for name, fail := range map[string]func(w http.ResponseWriter) bool{
		"connection lost": func(w http.ResponseWriter) bool {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return true
		},
		"refused by the command": func(w http.ResponseWriter) bool {
			http.Error(w, "refused", http.StatusForbidden)
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newLoginMist(t)
			front, _ := m.adminFront(t, adminTestPassword)
			get := func() {
				resp := getCtx(t, front.URL+"/_mist/api2?command="+url.QueryEscape(`{"made_up":1}`))
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			get()
			m.set(func() { m.fail = fail })
			get()
			get()
			if _, ran := m.state(); len(ran) != 3 {
				t.Fatalf("Mist ran %d requests, want 3: %q", len(ran), ran)
			}
		})
	}
}

func TestMistAdminProxyRefusesABodyItCannotResend(t *testing.T) {
	m := newLoginMist(t)
	front, _ := m.adminFront(t, adminTestPassword)
	status, _ := adminPost(t, front, `{"x":"`+strings.Repeat("x", mistAdminBodyLimit)+`"}`)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d", status, http.StatusRequestEntityTooLarge)
	}
	if requests, _ := m.state(); requests != 0 {
		t.Errorf("Mist got %d requests, want none", requests)
	}
}

// The browser's own credentials never reach Mist, and Mist's login replaces
// them.
func TestMistAdminProxyReplacesTheBrowsersAuthorization(t *testing.T) {
	received := make(chan http.Header, 4)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { received <- r.Header.Clone() }))
	defer server.Close()
	gin.SetMode(gin.TestMode)
	proxy := MistAdminProxy(server.URL, func() mist.ClientConfig {
		return mist.ClientConfig{Username: adminTestUser, Password: adminTestPassword}
	}, logging.NewLogger())
	r := gin.New()
	r.Any("/_mist/*proxy", proxy)
	front := httptest.NewServer(r)
	defer front.Close()

	address := strings.TrimPrefix(front.URL, "http://")
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Connection names a header for removal, which must not remove the login.
	_, _ = io.WriteString(conn, "GET /_mist/api2 HTTP/1.1\r\nHost: "+address+"\r\nConnection: close, Authorization\r\n"+
		"Authorization: Bearer platform-token\r\nCookie: fw_mist_admin=operator-session\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	header := <-received
	if got := header.Values("Authorization"); len(got) != 1 || !strings.HasPrefix(got[0], "json {") || strings.Contains(got[0], "platform-token") {
		t.Errorf("Authorization = %q, want only Mist's login", got)
	}
	if got := header.Get("Cookie"); got != "" {
		t.Errorf("Cookie = %q, want none", got)
	}
}
