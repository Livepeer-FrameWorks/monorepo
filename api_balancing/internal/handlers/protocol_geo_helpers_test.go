package handlers

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/gin-gonic/gin"
)

func ginCtxWithReq(req *http.Request) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	return c
}

// Authenticated nodes can provide source-routing coordinates. Missing coordinates
// remain unknown rather than silently locating the source at (0,0).
func TestGetLatLon(t *testing.T) {
	const cfHeader = "CF-IPLatitude"
	const proxyHeader = "X-Geo-Lat"
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthenticatedNodeCluster, "source-cluster")

	t.Run("cloudflare header wins for lat", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?lat=10", nil)
		req.Header.Set(cfHeader, "51.5")
		req.Header.Set(proxyHeader, "20")
		c := ginCtxWithReq(req)
		if got := getLatLon(c, req.URL.Query(), "lat", proxyHeader); got != 51.5 {
			t.Fatalf("got %v, want CF value 51.5", got)
		}
	})

	t.Run("proxy header wins over query when no CF header", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?lat=10", nil)
		req.Header.Set(proxyHeader, "20")
		c := ginCtxWithReq(req)
		if got := getLatLon(c, req.URL.Query(), "lat", proxyHeader); got != 20 {
			t.Fatalf("got %v, want proxy header 20", got)
		}
	})

	t.Run("cloudflare header wins for lon", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?lon=1", nil)
		req.Header.Set("CF-IPLongitude", "4.35")
		c := ginCtxWithReq(req)
		if got := getLatLon(c, req.URL.Query(), "lon", "X-Geo-Lon"); got != 4.35 {
			t.Fatalf("got %v, want CF longitude 4.35", got)
		}
	})

	t.Run("query param used as last resort", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?lon=4.9", nil)
		c := ginCtxWithReq(req)
		// queryKey "lon" so the CF-IPLongitude branch is exercised (absent here).
		if got := getLatLon(c, req.URL.Query(), "lon", "X-Geo-Lon"); got != 4.9 {
			t.Fatalf("got %v, want query 4.9", got)
		}
	})

	t.Run("nothing present yields NaN", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		c := ginCtxWithReq(req)
		if got := getLatLon(c, req.URL.Query(), "lat", proxyHeader); !math.IsNaN(got) {
			t.Fatalf("got %v, want NaN", got)
		}
	})

	t.Run("malformed value falls through to next source", func(t *testing.T) {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?lat=12.5", nil)
		req.Header.Set(cfHeader, "not-a-number")
		c := ginCtxWithReq(req)
		// CF header is present but unparseable -> skip it, fall to query.
		if got := getLatLon(c, req.URL.Query(), "lat", proxyHeader); got != 12.5 {
			t.Fatalf("got %v, want query fallback 12.5", got)
		}
	})
}

// TestGetTagAdjustments pins the tag-weight-adjustment parse precedence (header
// JSON before query JSON) and, critically, that malformed JSON is swallowed
// into an empty map rather than propagating an error or a nil that a caller
// might index. Tag adjustments bias node selection, so a bad value must degrade
// to "no adjustment", never crash routing.
func TestGetTagAdjustments(t *testing.T) {
	t.Run("header JSON wins over query", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/?tag_adjust=%7B%22q%22%3A1%7D", nil)
		req.Header.Set("X-Tag-Adjust", `{"h":5}`)
		c := ginCtxWithReq(req)
		got := getTagAdjustments(c, req.URL.Query())
		if got["h"] != 5 {
			t.Fatalf("got %v, want header adjustment h=5", got)
		}
		if _, ok := got["q"]; ok {
			t.Fatalf("query adjustment must be ignored when header present: %v", got)
		}
	})

	t.Run("query JSON used when no header", func(t *testing.T) {
		q := url.Values{"tag_adjust": {`{"q":3}`}}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/?"+q.Encode(), nil)
		c := ginCtxWithReq(req)
		got := getTagAdjustments(c, req.URL.Query())
		if got["q"] != 3 {
			t.Fatalf("got %v, want query adjustment q=3", got)
		}
	})

	t.Run("malformed header JSON degrades to empty, not error", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		req.Header.Set("X-Tag-Adjust", "{not json")
		c := ginCtxWithReq(req)
		got := getTagAdjustments(c, req.URL.Query())
		if len(got) != 0 {
			t.Fatalf("malformed header should yield empty map, got %v", got)
		}
	})

	t.Run("nothing present yields empty non-nil map", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		c := ginCtxWithReq(req)
		got := getTagAdjustments(c, req.URL.Query())
		if got == nil {
			t.Fatal("expected non-nil empty map")
		}
		if len(got) != 0 {
			t.Fatalf("expected empty map, got %v", got)
		}
	})
}
