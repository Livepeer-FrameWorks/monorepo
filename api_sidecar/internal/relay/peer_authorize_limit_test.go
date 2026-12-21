package relay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowAuthorizer holds every question until release closes.
type slowAuthorizer struct {
	release chan struct{}
	open    atomic.Int64
	fromB   atomic.Int64
}

func (a *slowAuthorizer) AuthorizeRelayPull(_ context.Context, grantID, _, _ string) (bool, error) {
	a.open.Add(1)
	if strings.HasPrefix(grantID, "b-") {
		a.fromB.Add(1)
	}
	<-a.release
	return false, nil
}

// Every unknown grant is a question on the node's one control stream, which its
// stream triggers share. A caller that sends made-up grants is held to its own
// share, and another peer's grant is still asked about.
func TestOneCallerCannotFloodTheControlStreamWithGrants(t *testing.T) {
	authz := &slowAuthorizer{release: make(chan struct{})}
	router := newAuthRouter(newAuthTestServer(t, authz))
	get := func(clientIP, grant string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPeerReqPath, nil)
		req.RemoteAddr = "127.0.0.1:4000" // Caddy's hop
		req.Header.Set("X-Forwarded-For", clientIP)
		req.Header.Set("Authorization", "Bearer "+grant)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	const callers = 200
	var done sync.WaitGroup
	var busy atomic.Int64
	for i := range callers {
		done.Go(func() {
			// A made-up first hop must not give the caller a new share.
			w := get(fmt.Sprintf("192.0.2.%d, 198.51.100.7", i), fmt.Sprintf("a-%d", i))
			if w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "" {
				busy.Add(1)
			}
		})
	}
	settle := time.Now().Add(2 * time.Second)
	for time.Now().Before(settle) && authz.open.Load()+busy.Load() < callers {
		time.Sleep(5 * time.Millisecond)
	}
	if got := authz.open.Load(); got > 32 {
		t.Errorf("one caller has %d grant questions open at once, want at most 32", got)
	}
	done.Go(func() { get("203.0.113.9", "b-1") })
	for deadline := time.Now().Add(2 * time.Second); authz.fromB.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if authz.fromB.Load() != 1 {
		t.Error("another peer's grant was not asked about")
	}
	close(authz.release)
	done.Wait()

	if w := get("198.51.100.7", "a-after"); w.Code != http.StatusUnauthorized {
		t.Errorf("status %d after the flood ended, want an answered 401", w.Code)
	}
}
