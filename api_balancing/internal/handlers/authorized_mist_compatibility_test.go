package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/gin-gonic/gin"
)

func TestAuthorizedMistCompatibilityAcceptsInputBalancerRequestShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := &appconfig.Foghorn{BalancerCapabilitySecret: "capability-test-secret"}
	settings.PublicBaseURL = "https://foghorn.example"
	useFoghornConfig(t, settings)

	manager := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	manager.SetNodeConnectionInfo(context.Background(), "edge-1", "edge.example", "tenant-1", "cluster-1", nil)
	previousLogger, previousLB := logger, lb
	logger = logging.NewLogger()
	lb = balancer.NewLoadBalancer(logger)
	t.Cleanup(func() { logger, lb = previousLogger, previousLB })

	base, err := url.Parse(control.FoghornBalancerBaseForNode("cluster-1", "edge-1"))
	if err != nil {
		t.Fatalf("parse capability base: %v", err)
	}
	base.Path = strings.TrimRight(base.Path, "/") + sourceByNodePathPrefix + "edge-1"
	base.RawPath = strings.TrimRight(base.EscapedPath(), "/") + sourceByNodePathPrefix + "edge-1"
	// This is the exact query shape MistInputBalancer creates after discarding
	// every query parameter from the configured balance URL.
	base.RawQuery = url.Values{"source": {"invalid!"}}.Encode()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, base.RequestURI(), nil)
	AuthorizedMistSourceHandler(c)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("Mist-shaped source request lost capability: %s", w.Body.String())
	}
}

func TestAuthorizedMistCompatibilityRejectsOperationsOutsideSourceLookup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := &appconfig.Foghorn{BalancerCapabilitySecret: "capability-test-secret"}
	settings.PublicBaseURL = "https://foghorn.example"
	useFoghornConfig(t, settings)

	manager := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	manager.SetNodeConnectionInfo(context.Background(), "edge-1", "edge.example", "tenant-1", "cluster-1", nil)

	for _, trailingPath := range []string{"/", "/other-stream"} {
		t.Run(trailingPath, func(t *testing.T) {
			base, err := url.Parse(control.FoghornBalancerBaseForNode("cluster-1", "edge-1"))
			if err != nil {
				t.Fatal(err)
			}
			base.Path = strings.TrimRight(base.Path, "/") + trailingPath
			base.RawPath = ""

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, base.RequestURI(), nil)
			AuthorizedMistSourceHandler(c)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want %d (body=%q)", w.Code, http.StatusForbidden, w.Body.String())
			}
		})
	}
}

func TestAuthorizedMistCompatibilityAllowsOneTrailingSlash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := &appconfig.Foghorn{BalancerCapabilitySecret: "capability-test-secret"}
	settings.PublicBaseURL = "https://foghorn.example"
	useFoghornConfig(t, settings)
	base, err := url.Parse(control.FoghornBalancerSourceForNode("private-cluster", "private-node"))
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "/", "//", "/other", "%2fother"} {
		t.Run(suffix, func(t *testing.T) {
			// No source query reaches MistSourceHandler's deterministic 400,
			// without a live stream, DNS or database lookup.
			router := gin.New()
			router.NoRoute(AuthorizedMistSourceHandler)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, base.String()+suffix, nil))
			want := http.StatusForbidden
			switch suffix {
			case "", "/":
				want = http.StatusBadRequest
			case "%2fother":
				want = http.StatusUnauthorized
			}
			if response.Code != want {
				t.Fatalf("source suffix %q status=%d body=%q, want %d", suffix, response.Code, response.Body.String(), want)
			}
		})
	}
}

func TestAuthorizedMistCompatibilityRefusesNodeOfSuspendedTenant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := &appconfig.Foghorn{BalancerCapabilitySecret: "capability-test-secret"}
	settings.PublicBaseURL = "https://foghorn.example"
	useFoghornConfig(t, settings)
	base, err := url.Parse(control.FoghornBalancerSourceForNode("cluster-1", "edge-1"))
	if err != nil {
		t.Fatal(err)
	}
	previous := nodeSuspended
	t.Cleanup(func() { nodeSuspended = previous })
	for name, want := range map[string]int{"edge-1": http.StatusForbidden, "edge-2": http.StatusBadRequest} {
		nodeSuspended = func(nodeID string) bool { return nodeID == name }
		router := gin.New()
		router.NoRoute(AuthorizedMistSourceHandler)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, base.String(), nil))
		if response.Code != want {
			t.Errorf("%s suspended: status = %d, want %d", name, response.Code, want)
		}
	}
}
