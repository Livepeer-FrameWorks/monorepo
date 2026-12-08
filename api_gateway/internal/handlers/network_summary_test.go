package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/publicnetwork"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/gin-gonic/gin"
)

type summaryReaderFunc func(ctx context.Context, window string) (*publicnetwork.Summary, error)

func (f summaryReaderFunc) Summary(ctx context.Context, window string) (*publicnetwork.Summary, error) {
	return f(ctx, window)
}

func serveNetworkSummary(t *testing.T, reader NetworkSummaryReader, target string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := &NetworkSummaryHandler{Summaries: reader}
	router.GET("/v1/network/summary", middleware.DemoModePostAuth(logging.NewLogger()), handler.Get)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestNetworkSummaryWindowParsing(t *testing.T) {
	var windows []string
	reader := summaryReaderFunc(func(_ context.Context, window string) (*publicnetwork.Summary, error) {
		windows = append(windows, window)
		return &publicnetwork.Summary{Window: publicnetwork.Window{Name: window}}, nil
	})
	for _, tc := range []struct {
		target string
		status int
	}{
		{"/v1/network/summary", http.StatusOK},
		{"/v1/network/summary?window=7d", http.StatusOK},
		{"/v1/network/summary?window=30d", http.StatusOK},
		{"/v1/network/summary?window=90d", http.StatusOK},
		{"/v1/network/summary?window=1y", http.StatusBadRequest},
		{"/v1/network/summary?window=", http.StatusBadRequest},
	} {
		rec := serveNetworkSummary(t, reader, tc.target, nil)
		if rec.Code != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.target, rec.Code, tc.status)
		}
		if tc.status == http.StatusOK && rec.Header().Get("Cache-Control") != "public, max-age=30, stale-while-revalidate=30" {
			t.Fatalf("%s: Cache-Control %q", tc.target, rec.Header().Get("Cache-Control"))
		}
	}
	if len(windows) != 4 || windows[0] != "24h" || windows[3] != "90d" {
		t.Fatalf("windows passed to the reader = %v, want 24h default then 7d, 30d, 90d", windows)
	}
}

func TestNetworkSummaryUnavailableIsNotCached(t *testing.T) {
	reader := summaryReaderFunc(func(context.Context, string) (*publicnetwork.Summary, error) {
		return nil, errors.New("periscope down")
	})
	rec := serveNetworkSummary(t, reader, "/v1/network/summary", nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d Cache-Control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestNetworkSummaryDemoModeNeverReadsThePlatform(t *testing.T) {
	reader := summaryReaderFunc(func(context.Context, string) (*publicnetwork.Summary, error) {
		t.Fatal("demo request reached the platform reader")
		return nil, nil
	})
	rec := serveNetworkSummary(t, reader, "/v1/network/summary?window=90d", http.Header{"X-Demo-Mode": []string{"true"}})
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d Cache-Control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	var body publicnetwork.Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Window.Name != "90d" || body.Window.Interval != "1d" || len(body.Series) != 90 || body.Totals.PeakViewers != nil || len(body.Regions) == 0 {
		t.Fatalf("demo summary = window %+v points %d peak %v regions %d", body.Window, len(body.Series), body.Totals.PeakViewers, len(body.Regions))
	}
}
