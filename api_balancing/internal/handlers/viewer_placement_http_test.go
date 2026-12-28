package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestPreparedViewerHTTPResolvesRequestedManifestBeforePreparation(t *testing.T) {
	for _, tc := range []struct {
		path, protocol, endpoint string
		status                   int
	}{
		{"public/hls/index.m3u8", "hls", "https://us.example/hls/public/index.m3u8", http.StatusTemporaryRedirect},
		{"public/cmaf/index.mpd", "dash", "https://us.example/cmaf/public/index.mpd", http.StatusTemporaryRedirect},
		{"public/cmaf/index.m3u8", "cmaf", "https://us.example/cmaf/public/index.m3u8", http.StatusTemporaryRedirect},
		{"public/WHEP", "whep", "https://us.example/whep/public", http.StatusTemporaryRedirect},
		{"public.mpd", "dash", "https://us.example/cmaf/public/index.mpd", http.StatusTemporaryRedirect},
		{"public.html", "mist_html", "https://us.example/public.html", http.StatusTemporaryRedirect},
		{"public/all", "auto", "wss://us.example/webrtc/public", http.StatusOK},
		{"public", "auto", "wss://us.example/webrtc/public", http.StatusOK},
		{"public/hls/index.mpd", "", "", http.StatusBadRequest},
		{"public/whep/index.m3u8", "", "", http.StatusBadRequest},
		{"public/cmaf/../index.mpd", "", "", http.StatusBadRequest},
		{"public/unknown", "", "", http.StatusBadRequest},
	} {
		t.Run(tc.path, func(t *testing.T) {
			setupPreparedViewerHTTP(t, false)
			calls := 0
			SetViewerPlacementPreparer(viewerPlacementFunc(func(_ context.Context, req control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
				calls++
				if req.Protocol != tc.protocol || req.PlaybackID != "public" || req.TenantID != "owner" || req.StreamID != "stream" || req.InternalName != "internal" || req.Location != nil {
					t.Fatalf("HTTP identity or requested manifest lost: %+v", req)
				}
				return preparedHTTPViewer(t, req, tc.endpoint), nil
			}))
			c, w := playbackCtxArms(t, tc.path)
			c.Request.URL.RawQuery = "lat=40.7&lon=-74"
			c.Request.Header.Set("X-Latitude", "40.7")
			c.Request.Header.Set("X-Longitude", "-74")
			HandleGenericViewerPlayback(c)
			if w.Code != tc.status {
				t.Fatalf("HTTP status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.status == http.StatusBadRequest {
				if calls != 0 || w.Header().Get("Location") != "" {
					t.Fatal("conflicting manifest prepared or redirected media")
				}
				return
			}
			if calls != 1 {
				t.Fatalf("prepared %d destinations", calls)
			}
			if tc.status == http.StatusOK {
				var response struct {
					Primary struct {
						URL    string `json:"url"`
						NodeID string `json:"nodeId"`
					} `json:"primary"`
					Fallbacks []json.RawMessage `json:"fallbacks"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Primary.NodeID != "us-edge" || len(response.Fallbacks) != 0 {
					t.Fatalf("JSON response=%s err=%v", w.Body.String(), err)
				}
				return
			}
			u, err := url.Parse(w.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			u.RawQuery = ""
			if u.String() != tc.endpoint {
				t.Fatalf("HTTP changed prepared destination: got %s want %s", u, tc.endpoint)
			}
		})
	}
}

func TestPreparedViewerHTTPDeniesBeforePreparationAndFailsWithoutFallback(t *testing.T) {
	for _, denied := range []bool{true, false} {
		t.Run(map[bool]string{true: "billing-denied", false: "placement-unavailable"}[denied], func(t *testing.T) {
			setupPreparedViewerHTTP(t, denied)
			calls := 0
			SetViewerPlacementPreparer(viewerPlacementFunc(func(context.Context, control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
				calls++
				return balancer.PlacementPreparationResult{}, errors.New("private destination unavailable")
			}))
			c, w := playbackCtxArms(t, "public/hls")
			HandleGenericViewerPlayback(c)
			want, wantCalls := http.StatusServiceUnavailable, 1
			if denied {
				want, wantCalls = http.StatusForbidden, 0
			}
			if w.Code != want || calls != wantCalls || w.Header().Get("Location") != "" {
				t.Fatalf("failed placement bypassed: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
		})
	}
}

func TestDVRHTTPRejectsConflictingManifestBeforeDispatch(t *testing.T) {
	setupPreparedViewerHTTP(t, false)
	startCommodoreFakeArms(t, &commodoreArmsFake{artifactPlaybackID: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
		return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: true, ContentType: "dvr", ArtifactHash: "recording-hash", InternalName: "recording", TenantId: "owner", StreamId: "parent"}, nil
	}})
	c, w := playbackCtxArms(t, "recording-public/hls/index.mpd")
	HandleGenericViewerPlayback(c)
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Fatalf("DVR skipped manifest validation: status=%d body=%s", w.Code, w.Body.String())
	}
}

func setupPreparedViewerHTTP(t *testing.T, denied bool, override ...*commodoreBalancingFake) {
	t.Helper()
	balancingTestEnv(t)
	t.Cleanup(control.SetupTestRegistry("", nil))
	previous, oldLB, oldProcessor, oldGeo := viewerPlacementPreparer, lb, triggerProcessor, geoipReader
	lb, triggerProcessor, geoipReader = nil, nil, nil
	t.Cleanup(func() {
		viewerPlacementPreparer, lb, triggerProcessor, geoipReader = previous, oldLB, oldProcessor, oldGeo
	})
	fake := &commodoreBalancingFake{playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
		return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+internal", TenantId: "owner", StreamId: "stream"}, nil
	}}
	if len(override) > 0 {
		fake = override[0]
	}
	startBalancingCommodoreFake(t, fake)
	startQuartermasterFake(t, &fakeTenantService{validate: func(context.Context, *quartermasterpb.ValidateTenantRequest) (*quartermasterpb.ValidateTenantResponse, error) {
		return &quartermasterpb.ValidateTenantResponse{Valid: !denied, IsActive: !denied, TenantId: "owner", BillingModel: "postpaid"}, nil
	}})
}

func preparedHTTPViewer(t *testing.T, req control.ViewerPlacementRequest, endpoint string) balancer.PlacementPreparationResult {
	t.Helper()
	now := time.Now()
	attempt, err := placement.NewPreparationAttemptID(now)
	if err != nil {
		t.Fatal(err)
	}
	return balancer.PlacementPreparationResult{Outcome: balancer.PlacementAccepted, TenantID: req.TenantID, ObjectID: sharedauthority.LiveStreamAuthorityID(req.StreamID), SourceGeneration: "source", NodeID: "us-edge", ClusterID: "us", Protocol: req.Protocol, Endpoint: endpoint, PublicBaseURL: "https://us.example", OutputsJSON: viewerOutputsJSON, AttemptID: attempt, ExpiresAt: now.Add(10 * time.Second)}
}

func TestPreparedViewerHTTPReportsLiveSourceState(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cause        error
		status       int
		code         string
		retryAfter   string
		cacheControl string
	}{
		{"starting", control.ErrLiveSourceStarting, http.StatusServiceUnavailable, "STREAM_STARTING", "1", ""},
		// Players and CDNs polling an offline stream get a short shared
		// cache lifetime and an advised retry instead of a fresh resolve each time.
		{"offline", control.ErrLiveSourceOffline, http.StatusNotFound, "STREAM_OFFLINE", "2", "max-age=2"},
		{"ended source", federation.ErrSourceNotServing, http.StatusNotFound, "STREAM_OFFLINE", "2", "max-age=2"},
		{"capacity", balancer.ErrPlacementUnavailable, http.StatusServiceUnavailable, "PLAYBACK_PLACEMENT_UNAVAILABLE", "1", ""},
		{"no node offers the format", fmt.Errorf("%w: %w", balancer.ErrPlacementUnavailable, balancer.ErrPlacementProtocolNotOffered), http.StatusNotFound, "PROTOCOL_NOT_AVAILABLE", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupPreparedViewerHTTP(t, false)
			SetViewerPlacementPreparer(viewerPlacementFunc(func(context.Context, control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
				return balancer.PlacementPreparationResult{}, fmt.Errorf("resolve source: %w", tc.cause)
			}))
			c, w := playbackCtxArms(t, "public/hls/index.m3u8")
			HandleGenericViewerPlayback(c)
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || body.Code != tc.code || w.Header().Get("Retry-After") != tc.retryAfter || w.Header().Get("Location") != "" {
				t.Fatalf("status=%d retry-after=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
			if tc.cacheControl != "" && w.Header().Get("Cache-Control") != tc.cacheControl {
				t.Fatalf("cache-control=%q, want %q", w.Header().Get("Cache-Control"), tc.cacheControl)
			}
		})
	}
}

// A signed refusal is a 403 the client must not retry; authority that is not
// ready or a dependency that is unavailable is a 503 retried after 2 s.
func TestPreparedViewerHTTPMapsPlacementAuthorityErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cause      error
		status     int
		code       string
		retryAfter string
	}{
		{"authority denied", balancer.ErrPlacementAuthorityDenied, http.StatusForbidden, "PLAYBACK_PLACEMENT_DENIED", ""},
		{"permission denied", grpcstatus.Error(codes.PermissionDenied, "policy refuses"), http.StatusForbidden, "PLAYBACK_PLACEMENT_DENIED", ""},
		{"authority not ready", balancer.ErrPlacementAuthorityNotReady, http.StatusServiceUnavailable, "PLAYBACK_PLACEMENT_UNAVAILABLE", "2"},
		{"unavailable", grpcstatus.Error(codes.Unavailable, "observation unavailable"), http.StatusServiceUnavailable, "PLAYBACK_PLACEMENT_UNAVAILABLE", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupPreparedViewerHTTP(t, false)
			SetViewerPlacementPreparer(viewerPlacementFunc(func(context.Context, control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
				return balancer.PlacementPreparationResult{}, fmt.Errorf("prepare viewer: %w", tc.cause)
			}))
			c, w := playbackCtxArms(t, "public/hls/index.m3u8")
			HandleGenericViewerPlayback(c)
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || body.Code != tc.code || w.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("status=%d retry-after=%q body=%s; want %d %s retry-after=%q", w.Code, w.Header().Get("Retry-After"), w.Body.String(), tc.status, tc.code, tc.retryAfter)
			}
		})
	}
}

// A DVR or stored-media preparation that ran out of its budget, found no
// destination, or whose attempt was abandoned is a retryable 503 for every
// content type, not a resolution failure.
func TestViewerResolveFailureRetriesExhaustedPreparation(t *testing.T) {
	balancingTestEnv(t)
	for _, contentType := range []string{"dvr", "vod", "clip"} {
		for _, tc := range []struct {
			name  string
			cause error
		}{
			{"remote deadline", grpcstatus.Error(codes.DeadlineExceeded, "context deadline exceeded")},
			{"local budget", context.DeadlineExceeded},
			{"aborted attempt", grpcstatus.Error(codes.Aborted, "placement attempt is expired")},
			{"no destination", balancer.ErrPlacementUnavailable},
		} {
			c, w := playbackCtxArms(t, "public/hls/index.m3u8")
			respondViewerResolveFailure(c, nil, contentType, fmt.Errorf("prepare viewer: %w", tc.cause))
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusServiceUnavailable || body.Code != "PLAYBACK_PLACEMENT_UNAVAILABLE" || w.Header().Get("Retry-After") == "" {
				t.Errorf("%s %s: status=%d retry-after=%q body=%s, want a retryable 503", contentType, tc.name, w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
		}
		c, w := playbackCtxArms(t, "public/hls/index.m3u8")
		respondViewerResolveFailure(c, nil, contentType, errors.New("viewer preparation does not match the requested destination"))
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: invalid preparation answered %d, want 500", contentType, w.Code)
		}
	}
}

// Direct HLS requests against an offline stream arrive once per player poll.
// The refusal is logged once per stream per minute, not once per request.
func TestPreparedViewerHTTPLogsOfflineRefusalOncePerStream(t *testing.T) {
	setupPreparedViewerHTTP(t, false)
	SetViewerPlacementPreparer(viewerPlacementFunc(func(context.Context, control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		return balancer.PlacementPreparationResult{}, control.ErrLiveSourceOffline
	}))
	var out bytes.Buffer
	captured := logrus.New()
	captured.SetOutput(&out)
	previous := logger
	logger = captured
	t.Cleanup(func() { logger = previous })
	for range 20 {
		c, w := playbackCtxArms(t, "public/hls/index.m3u8")
		HandleGenericViewerPlayback(c)
		if w.Code != http.StatusNotFound {
			t.Fatalf("offline request status = %d", w.Code)
		}
	}
	if got := strings.Count(out.String(), "no present publisher"); got > 1 {
		t.Fatalf("20 offline requests logged %d refusal lines, want at most 1", got)
	}
}
