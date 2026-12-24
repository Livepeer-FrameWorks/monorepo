package mcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/mcp/preflight"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const sessionGuardTestSecret = "mcp-session-guard"

func newSessionGuardTestServer(t *testing.T) *Server {
	t.Helper()
	serviceClients := &clients.ServiceClients{Purser: &clientstest.FakePurser{
		GetTenantAdmissionStatusFn: func(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
			return &purserpb.GetTenantAdmissionStatusResponse{}, nil
		},
	}}
	return &Server{
		mcpServer:      mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil),
		logger:         logging.NewLogger(),
		jwtSecret:      []byte(sessionGuardTestSecret),
		serviceClients: serviceClients,
		preflightCheck: preflight.NewChecker(serviceClients, logging.NewLogger()),
	}
}

type mcpHTTPCaller struct {
	t       *testing.T
	handler http.Handler
}

func (c mcpHTTPCaller) do(method, remoteAddr, sessionID, bearer, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequestWithContext(c.t.Context(), method, "/mcp", strings.NewReader(body))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	return rec
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`

func (c mcpHTTPCaller) initialize(remoteAddr, bearer string) (string, int) {
	c.t.Helper()
	rec := c.do(http.MethodPost, remoteAddr, "", bearer, initializeBody)
	return rec.Header().Get("Mcp-Session-Id"), rec.Code
}

// touch sends a message on an existing session and returns the HTTP status;
// 404 means the session no longer exists.
func (c mcpHTTPCaller) touch(remoteAddr, sessionID, bearer string) int {
	c.t.Helper()
	return c.do(http.MethodPost, remoteAddr, sessionID, bearer, `{"jsonrpc":"2.0","method":"notifications/initialized"}`).Code
}

func sessionGuardToken(t *testing.T, tenant string) string {
	t.Helper()
	signed, err := auth.GenerateSessionJWT("user-"+tenant, tenant, tenant+"@example.test", "owner", nil, time.Time{}, []byte(sessionGuardTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Anonymous initialize opens a session held in memory for the idle timeout.
// One caller may open only a bounded number of them, and an IPv6 /64 counts as
// one caller whichever address in it each request comes from.
func TestHTTPHandlerLimitsAnonymousSessionCreationPerCaller(t *testing.T) {
	const allowed = mcpSessionCreatesPerIP
	c := mcpHTTPCaller{t: t, handler: newSessionGuardTestServer(t).HTTPHandler()}

	for i := range allowed {
		addr := fmt.Sprintf("[2001:db8:1:2::%x]:4000", i+1)
		if id, code := c.initialize(addr, ""); id == "" || code != http.StatusOK {
			t.Fatalf("initialize %d from %s: status %d session %q, want a session", i+1, addr, code, id)
		}
	}
	rec := c.do(http.MethodPost, "[2001:db8:1:2:ffff::1]:4000", "", "", initializeBody)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Mcp-Session-Id") != "" {
		body, _ := io.ReadAll(rec.Body)
		t.Fatalf("initialize %d from the same /64: status %d session %q body %s, want 429 and no session", allowed+1, rec.Code, rec.Header().Get("Mcp-Session-Id"), body)
	}
	if id, code := c.initialize("[2001:db8:1:3::1]:4000", ""); id == "" || code != http.StatusOK {
		t.Fatalf("initialize from another /64: status %d session %q, want a session", code, id)
	}
	if id, code := c.initialize("203.0.113.9:4000", sessionGuardToken(t, "tenant-a")); id == "" || code != http.StatusOK {
		t.Fatalf("authenticated initialize: status %d session %q, want a session", code, id)
	}
}

// When the session table is full, a new session evicts the least recently used
// anonymous session. Authenticated sessions are never evicted to make room, and
// an anonymous caller is refused once only authenticated sessions remain.
func TestHTTPHandlerSessionCapEvictsLeastRecentlyUsedAnonymousSession(t *testing.T) {
	s := newSessionGuardTestServer(t)
	s.maxSessions = 3
	c := mcpHTTPCaller{t: t, handler: s.HTTPHandler()}
	tokenA := sessionGuardToken(t, "tenant-a")

	authA, _ := c.initialize("203.0.113.1:4000", tokenA)
	anonB, _ := c.initialize("198.51.100.2:4000", "")
	anonC, _ := c.initialize("198.51.100.3:4000", "")
	if authA == "" || anonB == "" || anonC == "" {
		t.Fatalf("setup sessions: a=%q b=%q c=%q", authA, anonB, anonC)
	}
	// B is used after C was opened, so C is the least recently used.
	if code := c.touch("198.51.100.2:4000", anonB, ""); code == http.StatusNotFound {
		t.Fatalf("touch B: session missing")
	}

	anonD, code := c.initialize("198.51.100.4:4000", "")
	if anonD == "" || code != http.StatusOK {
		t.Fatalf("anonymous initialize at cap: status %d session %q, want a session", code, anonD)
	}
	if code := c.touch("198.51.100.3:4000", anonC, ""); code != http.StatusNotFound {
		t.Fatalf("least recently used anonymous session C: touch status %d, want 404 after eviction", code)
	}
	if code := c.touch("198.51.100.2:4000", anonB, ""); code == http.StatusNotFound {
		t.Fatalf("recently used anonymous session B was evicted")
	}
	if code := c.touch("203.0.113.1:4000", authA, tokenA); code == http.StatusNotFound {
		t.Fatalf("authenticated session A was evicted by an anonymous session")
	}

	// Two authenticated sessions displace the remaining anonymous ones.
	for i, tenant := range []string{"tenant-e", "tenant-f"} {
		id, code := c.initialize(fmt.Sprintf("203.0.113.%d:4000", 10+i), sessionGuardToken(t, tenant))
		if id == "" || code != http.StatusOK {
			t.Fatalf("authenticated initialize %s at cap: status %d session %q", tenant, code, id)
		}
	}
	if code := c.touch("203.0.113.1:4000", authA, tokenA); code == http.StatusNotFound {
		t.Fatalf("authenticated session A was evicted")
	}
	rec := c.do(http.MethodPost, "198.51.100.5:4000", "", "", initializeBody)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("anonymous initialize with only authenticated sessions at cap: status %d session %q, want 503 and no session", rec.Code, rec.Header().Get("Mcp-Session-Id"))
	}
}

// Accounts that fill the session table lose their own sessions to a caller
// that holds fewer, so they cannot lock other accounts out.
func TestSessionCapEvictsFromTheAccountHoldingTheMost(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Header.Get(mcpSessionIDHeader) == "" {
			w.Header().Set(mcpSessionIDHeader, r.Header.Get("X-Test-New-Session"))
		}
		w.WriteHeader(http.StatusOK)
	})
	guard := newMCPSessionGuard(next, 5, time.Hour)
	open := func(tenant, session string) int {
		req := httptest.NewRequestWithContext(context.WithValue(t.Context(), ctxkeys.KeyTenantID, tenant), http.MethodPost, "/mcp", http.NoBody)
		req.Header.Set("X-Test-New-Session", session)
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, s := range [][2]string{{"small", "small-1"}, {"big", "big-1"}, {"big", "big-2"}, {"big", "big-3"}, {"big", "big-4"}} {
		if code := open(s[0], s[1]); code != http.StatusOK {
			t.Fatalf("open %s: status %d", s[1], code)
		}
	}
	if code := open("newcomer", "newcomer-1"); code != http.StatusOK {
		t.Fatalf("newcomer at the cap: status %d, want a session", code)
	}
	if code := open("big", "big-5"); code != http.StatusOK {
		t.Fatalf("largest holder at the cap: status %d, want a session in place of its own oldest", code)
	}
	for session, want := range map[string]bool{"small-1": true, "newcomer-1": true, "big-1": false, "big-2": false, "big-3": true, "big-4": true, "big-5": true} {
		if _, held := guard.sessions[session]; held != want {
			t.Errorf("session %s held = %v, want %v", session, held, want)
		}
	}
}
