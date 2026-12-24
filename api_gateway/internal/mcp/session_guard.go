package mcp

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	pkgmiddleware "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
)

const (
	// mcpMaxSessions bounds the streamable sessions Bridge holds in memory.
	mcpMaxSessions = 10000
	// mcpSessionCreateWindow is the window the per-caller creation budgets count in.
	mcpSessionCreateWindow = 10 * time.Minute
	// mcpSessionCreatesPerIP is how many sessions one anonymous caller (an IPv4
	// address or an IPv6 /64) may open per window.
	mcpSessionCreatesPerIP = 20
	// mcpSessionCreatesPerTenant is how many sessions one authenticated tenant
	// may open per window.
	mcpSessionCreatesPerTenant = 200

	mcpSessionIDHeader = "Mcp-Session-Id"
)

// mcpSessionGuard sits in front of the SDK's streamable handler and bounds the
// sessions it creates. A POST without a session ID makes the SDK open and keep a
// session for the idle timeout, so every such request is charged to a creation
// budget: anonymous callers per IPv4 address or IPv6 /64, authenticated callers
// per tenant. The session table is capped; at the cap a new session evicts the
// least recently used anonymous session (idle ones first). Anonymous traffic
// never displaces authenticated sessions. With only authenticated sessions at
// the cap, an authenticated caller takes the place of a session of the tenant
// that holds the most, so tenants that fill the table displace themselves.
type mcpSessionGuard struct {
	next        http.Handler
	maxSessions int
	idleTimeout time.Duration
	now         func() time.Time

	mu       sync.Mutex
	sessions map[string]*guardedSession
	pending  int
	seq      uint64
	budgets  map[string]*creationBudget
	pruned   time.Time
}

type guardedSession struct {
	anonymous bool
	tenantID  string
	inflight  int
	lastUsed  uint64
	lastSeen  time.Time
}

type creationBudget struct {
	windowStart time.Time
	count       int
}

func newMCPSessionGuard(next http.Handler, maxSessions int, idleTimeout time.Duration) *mcpSessionGuard {
	if maxSessions <= 0 {
		maxSessions = mcpMaxSessions
	}
	return &mcpSessionGuard{
		next:        next,
		maxSessions: maxSessions,
		idleTimeout: idleTimeout,
		now:         time.Now,
		sessions:    make(map[string]*guardedSession),
		budgets:     make(map[string]*creationBudget),
	}
}

// ServeHTTP expects r's context to carry the request's authenticated identity
// and client IP.
func (g *mcpSessionGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(mcpSessionIDHeader)
	switch {
	case sessionID != "" && r.Method == http.MethodDelete:
		g.next.ServeHTTP(w, r)
		g.forget(sessionID)
	case sessionID != "":
		g.serveExisting(w, r, sessionID)
	case r.Method == http.MethodPost:
		g.serveCreate(w, r)
	default:
		g.next.ServeHTTP(w, r)
	}
}

func (g *mcpSessionGuard) serveExisting(w http.ResponseWriter, r *http.Request, sessionID string) {
	g.mu.Lock()
	if sess := g.sessions[sessionID]; sess != nil {
		sess.inflight++
		g.seq++
		sess.lastUsed = g.seq
	}
	g.mu.Unlock()

	rec := &statusRecorder{ResponseWriter: w}
	g.next.ServeHTTP(rec, r)

	g.mu.Lock()
	defer g.mu.Unlock()
	sess := g.sessions[sessionID]
	if sess == nil {
		return
	}
	sess.inflight--
	sess.lastSeen = g.now()
	if rec.status == http.StatusNotFound {
		delete(g.sessions, sessionID)
	}
}

func (g *mcpSessionGuard) serveCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID := ctxkeys.GetTenantID(ctx)
	anonymous := tenantID == ""
	budgetKey := "tenant:" + tenantID
	budgetLimit := mcpSessionCreatesPerTenant
	if anonymous {
		budgetKey = "ip:" + pkgmiddleware.IPRateLimitKey(ctxkeys.GetClientIP(ctx))
		budgetLimit = mcpSessionCreatesPerIP
	}

	g.mu.Lock()
	now := g.now()
	g.pruneLocked(now)
	if retryAfter, ok := g.spendLocked(budgetKey, budgetLimit, now); !ok {
		g.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		http.Error(w, "too many MCP sessions opened from this caller", http.StatusTooManyRequests)
		return
	}
	var evict string
	if len(g.sessions)+g.pending >= g.maxSessions {
		evict = g.evictionCandidateLocked(func(sess *guardedSession) bool { return sess.anonymous })
		if evict == "" && !anonymous {
			if holder := g.largestHolderLocked(tenantID); holder != "" {
				evict = g.evictionCandidateLocked(func(sess *guardedSession) bool { return sess.tenantID == holder })
			}
		}
		if evict == "" {
			g.mu.Unlock()
			w.Header().Set("Retry-After", "60")
			http.Error(w, "MCP session capacity exhausted", http.StatusServiceUnavailable)
			return
		}
		delete(g.sessions, evict)
	}
	g.pending++
	g.mu.Unlock()

	if evict != "" {
		g.closeSession(evict)
	}

	rec := &statusRecorder{ResponseWriter: w}
	g.next.ServeHTTP(rec, r)

	g.mu.Lock()
	defer g.mu.Unlock()
	g.pending--
	if created := w.Header().Get(mcpSessionIDHeader); created != "" && rec.status < http.StatusBadRequest {
		g.seq++
		g.sessions[created] = &guardedSession{anonymous: anonymous, tenantID: tenantID, lastUsed: g.seq, lastSeen: g.now()}
	}
}

// largestHolderLocked returns the tenant holding the most sessions. It returns
// "" when that tenant is not the caller and holds at most one session more
// than the caller: taking one from it would only swap their places.
func (g *mcpSessionGuard) largestHolderLocked(caller string) string {
	held := make(map[string]int)
	for _, sess := range g.sessions {
		if !sess.anonymous {
			held[sess.tenantID]++
		}
	}
	largest := caller
	for tenantID, count := range held {
		if count > held[largest] {
			largest = tenantID
		}
	}
	if largest != caller && held[largest] <= held[caller]+1 {
		return ""
	}
	if held[largest] == 0 {
		return ""
	}
	return largest
}

// evictionCandidateLocked returns the least recently used session that
// eligible accepts, preferring one with no request in flight, or "" when none
// exists.
func (g *mcpSessionGuard) evictionCandidateLocked(eligible func(*guardedSession) bool) string {
	var idleID, busyID string
	var idleSeq, busySeq uint64
	for id, sess := range g.sessions {
		if !eligible(sess) {
			continue
		}
		if sess.inflight == 0 {
			if idleID == "" || sess.lastUsed < idleSeq {
				idleID, idleSeq = id, sess.lastUsed
			}
		} else if busyID == "" || sess.lastUsed < busySeq {
			busyID, busySeq = id, sess.lastUsed
		}
	}
	if idleID != "" {
		return idleID
	}
	return busyID
}

// spendLocked charges one creation to key's fixed-window budget.
func (g *mcpSessionGuard) spendLocked(key string, limit int, now time.Time) (time.Duration, bool) {
	b := g.budgets[key]
	if b == nil || now.Sub(b.windowStart) >= mcpSessionCreateWindow {
		b = &creationBudget{windowStart: now}
		g.budgets[key] = b
	}
	if b.count >= limit {
		return mcpSessionCreateWindow - now.Sub(b.windowStart), false
	}
	b.count++
	return 0, true
}

// pruneLocked drops sessions the SDK has closed for idleness and expired
// creation budgets. It runs at most once a minute.
func (g *mcpSessionGuard) pruneLocked(now time.Time) {
	if now.Sub(g.pruned) < time.Minute {
		return
	}
	g.pruned = now
	for id, sess := range g.sessions {
		if sess.inflight == 0 && g.idleTimeout > 0 && now.Sub(sess.lastSeen) > g.idleTimeout {
			delete(g.sessions, id)
		}
	}
	for key, b := range g.budgets {
		if now.Sub(b.windowStart) >= mcpSessionCreateWindow {
			delete(g.budgets, key)
		}
	}
}

func (g *mcpSessionGuard) forget(sessionID string) {
	g.mu.Lock()
	delete(g.sessions, sessionID)
	g.mu.Unlock()
}

// closeSession ends a session through the SDK's own DELETE handling, which
// closes it and removes it from the SDK's session table.
func (g *mcpSessionGuard) closeSession(sessionID string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, "/", http.NoBody)
	if err != nil {
		return
	}
	req.Header.Set(mcpSessionIDHeader, sessionID)
	g.next.ServeHTTP(&discardResponseWriter{header: http.Header{}}, req)
}

// statusRecorder records the response status. Unwrap keeps the underlying
// writer's capabilities reachable for http.ResponseController.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

type discardResponseWriter struct {
	header http.Header
}

func (d *discardResponseWriter) Header() http.Header         { return d.header }
func (d *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardResponseWriter) WriteHeader(int)             {}
