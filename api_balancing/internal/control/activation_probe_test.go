package control

import (
	"crypto/x509"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
)

func TestActivationProbe(t *testing.T) {
	for name, test := range map[string]struct {
		status   int
		trusted  bool
		verified bool
		requests int32
	}{
		"redirect":        {http.StatusFound, true, true, 1},
		"answer":          {http.StatusOK, true, true, 1},
		"bootstrap page":  {http.StatusServiceUnavailable, true, false, 12},
		"bad certificate": {http.StatusOK, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var requests, redirected atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
			defer target.Close()
			edge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if test.status == http.StatusFound {
					w.Header().Set("Location", target.URL)
				}
				w.WriteHeader(test.status)
			}))
			edge.Config.ErrorLog = log.New(io.Discard, "", 0)
			edge.StartTLS()
			defer edge.Close()

			roots, wait := activationProbeRoots, activationProbeWait
			t.Cleanup(func() { activationProbeRoots, activationProbeWait = roots, wait })
			activationProbeWait = time.Millisecond
			activationProbeRoots = func() (*x509.CertPool, error) {
				pool := x509.NewCertPool()
				if test.trusted {
					pool.AddCert(edge.Certificate())
				}
				return pool, nil
			}
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "edge", "", "", "cluster", nil)
			sm.SetProbeVerified("edge", false)
			t.Cleanup(SetupTestRegistry("edge", &dvrSourceStream{}))

			probeEdgeActivation("edge", edge.Listener.Addr().String(), "edge")

			if got := redirected.Load(); got != 0 {
				t.Errorf("the redirect's target got %d requests, want none", got)
			}
			if got := requests.Load(); got != test.requests {
				t.Errorf("the edge got %d requests, want %d", got, test.requests)
			}
			if got := sm.GetNodeState("edge").ProbeVerified; got != test.verified {
				t.Errorf("verified = %v, want %v", got, test.verified)
			}
			if connected := registry.conns["edge"] != nil; connected != test.verified {
				t.Errorf("connected = %v, want %v", connected, test.verified)
			}
		})
	}
}
