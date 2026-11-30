package mist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	authTestUser     = "frameworks"
	authTestPassword = "made-up-mist-password"
)

type authConnKey struct{}

// authMist answers /api2 as MistController does. A connection is authorized
// once a request on it carries a valid login, and a request on an unauthorized
// connection runs only if its own login is valid.
type authMist struct {
	*httptest.Server

	mu         sync.Mutex
	open       bool // Requests without X-Real-IP are authorized without a login.
	challenge  func(request int) string
	authorized map[net.Conn]bool
	requests   int
	logins     int // Requests with a password.
	ran        []map[string]any
	after      func(w http.ResponseWriter, command map[string]any) bool
}

func newAuthMist(t *testing.T) *authMist {
	t.Helper()
	m := &authMist{authorized: map[net.Conn]bool{}, challenge: func(int) string { return "challenge-1" }}
	m.Server = httptest.NewUnstartedServer(http.HandlerFunc(m.serve))
	m.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, authConnKey{}, conn)
	}
	m.Start()
	t.Cleanup(m.Close)
	return m
}

func (m *authMist) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests++
	var command map[string]any
	if err := json.Unmarshal([]byte(r.URL.Query().Get("command")), &command); err != nil {
		http.Error(w, "bad command", http.StatusBadRequest)
		return
	}
	conn, _ := r.Context().Value(authConnKey{}).(net.Conn)
	challenge := m.challenge(m.requests)
	login, _ := command["authorize"].(map[string]any)
	password, _ := login["password"].(string)
	if password != "" {
		m.logins++
	}
	if login["username"] == authTestUser && password == ControllerPasswordHash(authTestPassword, challenge) {
		m.authorized[conn] = true
	}
	if m.open && r.Header.Get("X-Real-IP") == "" {
		m.authorized[conn] = true
	}
	response := map[string]any{}
	if !m.authorized[conn] {
		response["authorize"] = map[string]any{"status": "CHALL", "challenge": challenge}
	} else {
		delete(command, "authorize")
		if len(command) > 0 {
			m.ran = append(m.ran, command)
			if m.after != nil && m.after(w, command) {
				return
			}
		}
		response["authorize"] = map[string]any{"status": "OK"}
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (m *authMist) set(change func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change()
}

func (m *authMist) runs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.ran)
}

func (m *authMist) client(password string, logger logging.Logger) *Client {
	return NewClient(logger, ClientConfig{BaseURL: m.URL, Username: authTestUser, Password: password})
}

// separateConnections makes the client open a connection for each request.
func separateConnections(t *testing.T, c *Client) {
	t.Helper()
	c.httpClient.Transport = &http.Transport{DisableKeepAlives: true}
}

func TestClientLogsInOnEveryConnection(t *testing.T) {
	m := newAuthMist(t)
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	for i := range 3 {
		if err := c.PushStart("live+x", "srt://example.com"); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
		if got := m.runs(); got != i+1 {
			t.Fatalf("after push %d Mist ran %d commands", i, got)
		}
	}
}

func TestClientFollowsAChangingChallenge(t *testing.T) {
	m := newAuthMist(t)
	// Each challenge serves two requests, so a command often meets a new one.
	m.challenge = func(request int) string { return "challenge-" + string(rune('a'+(request/2)%26)) }
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	for i := range 5 {
		if err := c.PushStart("live+x", "srt://example.com"); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
		if got := m.runs(); got != i+1 {
			t.Fatalf("after push %d Mist ran %d commands", i, got)
		}
	}
}

func TestClientStopsWhenTheChallengeNeverSettles(t *testing.T) {
	m := newAuthMist(t)
	m.challenge = func(request int) string { return strings.Repeat("x", request) }
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	err := c.PushStart("live+x", "srt://example.com")
	if err == nil || errors.Is(err, ErrMistAmbiguous) {
		t.Fatalf("error = %v, want a failure that is not ambiguous", err)
	}
	if m.requests > 5 || m.runs() != 0 {
		t.Fatalf("Mist got %d requests and ran %d commands", m.requests, m.runs())
	}
}

func TestClientWorksWithoutAChallenge(t *testing.T) {
	m := newAuthMist(t)
	m.open = true
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	if err := c.PushStart("live+x", "srt://example.com"); err != nil {
		t.Fatal(err)
	}
	if m.logins != 0 || m.runs() != 1 {
		t.Fatalf("Mist got %d logins and ran %d commands, want 0 and 1", m.logins, m.runs())
	}

	// Mist starts asking for a login while the client keeps running.
	m.set(func() { m.open = false })
	for i := range 2 {
		if err := c.PushStart("live+x", "srt://example.com"); err != nil {
			t.Fatalf("push %d after the change: %v", i, err)
		}
		if got := m.runs(); got != i+2 {
			t.Fatalf("after push %d Mist ran %d commands", i, got)
		}
	}
}

func TestClientStopsOnWrongCredentials(t *testing.T) {
	m := newAuthMist(t)
	c := m.client("wrong", logging.NewLogger())
	separateConnections(t, c)
	for call := 1; call <= 2; call++ {
		err := c.PushStart("live+x", "srt://example.com")
		if err == nil || errors.Is(err, ErrMistAmbiguous) {
			t.Fatalf("error = %v, want a failure that is not ambiguous", err)
		}
		if m.logins != call || m.runs() != 0 {
			t.Fatalf("after call %d Mist got %d logins and ran %d commands", call, m.logins, m.runs())
		}
	}
	if err := m.client(authTestPassword, logging.NewLogger()).PushStart("live+x", "srt://example.com"); err != nil {
		t.Fatalf("the right password: %v", err)
	}
}

func TestClientReportsMistWithoutAccounts(t *testing.T) {
	ran := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ran++
		_, _ = w.Write([]byte(`{"authorize":{"status":"NOACC"}}`))
	}))
	defer server.Close()
	c := NewClient(logging.NewLogger(), ClientConfig{BaseURL: server.URL, Username: authTestUser, Password: authTestPassword})
	c.authenticated = true // The account disappeared after the client logged in.
	if err := c.PushStart("live+x", "srt://example.com"); err == nil || errors.Is(err, ErrMistAmbiguous) {
		t.Fatalf("error = %v, want a failure that is not ambiguous", err)
	}
	if ran != 1 {
		t.Fatalf("Mist got %d requests, want 1", ran)
	}
}

// A command whose outcome is unknown must not be sent again, also when it
// follows a challenge.
func TestClientDoesNotResendAfterAnAmbiguousResult(t *testing.T) {
	m := newAuthMist(t)
	m.after = func(w http.ResponseWriter, _ map[string]any) bool {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return false
		}
		_ = conn.Close()
		return true
	}
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	if err := c.PushStart("live+x", "srt://example.com"); !errors.Is(err, ErrMistAmbiguous) {
		t.Fatalf("error = %v, want an ambiguous result", err)
	}
	// The next command first meets a new challenge.
	m.set(func() { m.challenge = func(int) string { return "challenge-2" } })
	if err := c.PushStart("live+x", "srt://example.com"); !errors.Is(err, ErrMistAmbiguous) {
		t.Fatalf("error = %v, want an ambiguous result", err)
	}
	if got := m.runs(); got != 2 {
		t.Fatalf("Mist ran %d commands, want 2", got)
	}
}

func TestCheckLogin(t *testing.T) {
	for _, open := range []bool{false, true} {
		for _, password := range []string{authTestPassword, "another-made-up-password"} {
			m := newAuthMist(t)
			m.open = open
			c := m.client(password, logging.NewLogger())
			// An earlier call must not stand in for the check.
			_, _ = c.GetActiveStreams()
			before := m.runs()
			m.set(func() { m.challenge = func(int) string { return "challenge-2" } })
			err := c.CheckLogin(t.Context())
			if password == authTestPassword && err != nil {
				t.Errorf("open=%t: %v", open, err)
			}
			if password != authTestPassword && !errors.Is(err, ErrMistLogin) {
				t.Errorf("open=%t with a wrong password: error = %v, want ErrMistLogin", open, err)
			}
			if err != nil && (strings.Contains(err.Error(), "challenge-") || strings.Contains(err.Error(), password)) {
				t.Errorf("error shows the login: %v", err)
			}
			if got := m.runs(); got != before {
				t.Errorf("open=%t: the check ran %d commands", open, got-before)
			}
		}
	}
}

func TestCheckLoginNeedsAnAnswerThatProvesIt(t *testing.T) {
	for body, refused := range map[string]bool{
		`{"authorize":{"status":"NOACC"}}`: true,
		`{"authorize":{"status":"OK"}}`:    true, // Also without a password.
		`{"authorize":{"status":"CHALL"}}`: true,
		`{}`:                               false,
		`not json`:                         false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		c := NewClient(logging.NewLogger(), ClientConfig{BaseURL: server.URL, Username: authTestUser, Password: authTestPassword})
		err := c.CheckLogin(t.Context())
		server.Close()
		if err == nil || errors.Is(err, ErrMistLogin) != refused {
			t.Errorf("%s: error = %v, want ErrMistLogin: %t", body, err, refused)
		}
	}
}

// net/http sends a GET again by itself when a reused connection closes before
// the response, which Mist can do after it ran the command.
func TestClientDoesNotResendOnAReusedConnection(t *testing.T) {
	m := newAuthMist(t)
	c := m.client(authTestPassword, logging.NewLogger())
	if err := c.PushStart("live+x", "srt://example.com"); err != nil {
		t.Fatal(err)
	}
	m.set(func() {
		m.after = func(w http.ResponseWriter, _ map[string]any) bool {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return false
			}
			_ = conn.Close()
			return true
		}
	})
	if err := c.PushStart("live+x", "srt://example.com"); !errors.Is(err, ErrMistAmbiguous) {
		t.Fatalf("error = %v, want an ambiguous result", err)
	}
	if got := m.runs(); got != 2 {
		t.Fatalf("Mist ran %d commands, want 2", got)
	}
}

func TestClientDoesNotChangeTheCommand(t *testing.T) {
	m := newAuthMist(t)
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	command := map[string]interface{}{"push_list": true}
	for range 2 {
		if _, err := c.makeAPIRequest(command); err != nil {
			t.Fatal(err)
		}
	}
	if len(command) != 1 || m.runs() != 2 {
		t.Fatalf("command = %v after %d runs", command, m.runs())
	}
}

func TestClientLogsInForConcurrentCallers(t *testing.T) {
	m := newAuthMist(t)
	m.challenge = func(request int) string { return "challenge-" + string(rune('a'+(request/20)%26)) }
	c := m.client(authTestPassword, logging.NewLogger())
	separateConnections(t, c)
	const callers, calls = 4, 5
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			for range calls {
				if _, err := c.PushList(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	group.Wait()
	if got := m.runs(); got != callers*calls {
		t.Fatalf("Mist ran %d commands, want %d", got, callers*calls)
	}
}

func TestClientKeepsItsLoginPrivate(t *testing.T) {
	m := newAuthMist(t)
	m.challenge = func(int) string { return "made-up-challenge" }
	logger := logging.NewLogger()
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	logger.SetLevel(logging.DebugLevel)
	c := m.client(authTestPassword, logger)
	separateConnections(t, c)
	if err := c.PushStart("live+x", "srt://example.com"); err != nil {
		t.Fatal(err)
	}

	// Following a redirect would send the login to another server.
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	m.after = func(w http.ResponseWriter, _ map[string]any) bool {
		w.Header().Set("Location", other.URL)
		w.WriteHeader(http.StatusFound)
		return true
	}
	redirected := c.PushStart("live+x", "srt://example.com")
	if redirected == nil || elsewhere != 0 {
		t.Fatalf("error = %v, %d requests followed the redirect", redirected, elsewhere)
	}

	c.BaseURL = "http://bad host"
	malformed := c.PushStart("live+x", "srt://example.com")
	if malformed == nil {
		t.Fatal("a malformed URL was accepted")
	}
	output := logs.String() + redirected.Error() + malformed.Error()
	for _, private := range []string{"made-up-challenge", authTestPassword, ControllerPasswordHash(authTestPassword, "made-up-challenge")} {
		if strings.Contains(output, private) {
			t.Errorf("logs or errors contain %q", private)
		}
	}
}

func TestClientUsesTheCurrentLogin(t *testing.T) {
	m := newAuthMist(t)
	password := "replaced-password"
	client := NewClient(logging.NewLogger(), ClientConfig{
		BaseURL:  m.URL,
		Username: "startup-user",
		Password: "startup-password",
		Login:    func() (string, string) { return authTestUser, password },
	})
	if _, err := client.makeAPIRequest(map[string]any{"made_up": 1}); err == nil || m.runs() != 0 {
		t.Fatalf("with another password: error %v after %d commands, want a refused login", err, m.runs())
	}
	if err := client.CheckLogin(t.Context()); !errors.Is(err, ErrMistLogin) {
		t.Fatalf("CheckLogin with another password = %v, want %v", err, ErrMistLogin)
	}
	password = authTestPassword
	if _, err := client.makeAPIRequest(map[string]any{"made_up": 2}); err != nil || m.runs() != 1 {
		t.Fatalf("with the new password: error %v after %d commands, want 1", err, m.runs())
	}
	if err := client.CheckLogin(t.Context()); err != nil {
		t.Fatalf("CheckLogin with the new password: %v", err)
	}
	password = "replaced-again"
	if _, err := client.makeAPIRequest(map[string]any{"made_up": 3}); err == nil || m.runs() != 1 {
		t.Fatalf("with the old password in Mist: error %v after %d commands, want a refused login", err, m.runs())
	}
}
