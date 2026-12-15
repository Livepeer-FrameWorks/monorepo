package control

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/playbackformat"
	"frameworks/api_balancing/internal/state"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func TestLivePlaybackCatalogUsesObservedTrackCompatibility(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	catalog := mist.PlaybackFormatCatalog{
		{Format: mist.FormatWHEP, URL: "http://HOST/whep/$", NoBFrames: true, Codecs: mist.CodecSets{{{"H264"}, {"opus"}}}},
		{Format: mist.FormatWAV, URL: "http://HOST/$.wav", Codecs: mist.CodecSets{{{"PCM"}}}},
		{Format: mist.FormatMP3, URL: "http://HOST/$.mp3", Codecs: mist.CodecSets{{{"MP3"}}}},
		{Format: mist.FormatHLS, URL: "http://HOST/hls/$/index.m3u8", Codecs: mist.CodecSets{{{"H264"}, {"AAC"}}}},
	}
	for _, bframes := range []bool{true, false} {
		sm.UpdateTrackList("internal", "edge", "tenant", "",
			&ipcpb.StreamTrack{TrackType: "video", Codec: "H264", HasBframes: &bframes},
			&ipcpb.StreamTrack{TrackType: "audio", Codec: "AAC"})
		outputs := playbackformat.Advertise(catalog, "https://edge.example", "public", streamPlaybackTracks("internal"), true)
		if outputs["HLS"] == nil || (outputs["WHEP"] != nil) == bframes || outputs["MP3"] != nil || outputs["WAV"] != nil {
			t.Fatalf("bframes=%t: incompatible playback advertisement %v", bframes, outputs)
		}
	}
}

type viewerPreparerFunc func(context.Context, ViewerPlacementRequest) (balancer.PlacementPreparationResult, error)

func (fn viewerPreparerFunc) PrepareViewer(ctx context.Context, req ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
	return fn(ctx, req)
}

func preparedViewer(t *testing.T, request ViewerPlacementRequest) balancer.PlacementPreparationResult {
	t.Helper()
	now := time.Now()
	attempt, err := placement.NewPreparationAttemptID(now)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "https://edge.example/media"
	rawOutputs := map[string]any{
		"HTTP": "http://HOST:18080/$.html", "WebRTC": "http://HOST:18080/webrtc/$", "WHEP": "http://HOST:18080/whep/$",
		"HLS": "http://HOST:18080/hls/$/index.m3u8", "DASH": "http://HOST:18080/dash/$/index.mpd", "HLS (CMAF)": "http://HOST:18080/cmaf/$/index.m3u8",
		"MP4": "http://HOST:18080/$.mp4", "EBML": "http://HOST:18080/$.webm", "frameworks:native-matroska": "http://HOST:18080/$.mkv", "WSRaw": "ws://HOST:18080/$.raw",
		"SmoothStreaming": "http://HOST:18080/smooth/$/Manifest",
	}
	endpoint := playbackformat.Resolve(mist.LegacyPlaybackFormatCatalog(rawOutputs), baseURL, request.Protocol, request.PlaybackID)
	if endpoint == "" {
		t.Fatalf("fixture does not advertise %q", request.Protocol)
	}
	encoded, err := json.Marshal(rawOutputs)
	if err != nil {
		t.Fatal(err)
	}
	return balancer.PlacementPreparationResult{Outcome: balancer.PlacementAccepted, TenantID: request.TenantID, ObjectID: sharedauthority.LiveStreamAuthorityID(request.StreamID),
		SourceGeneration: "generation", ClusterID: "us", NodeID: "us-edge", Protocol: request.Protocol, Endpoint: endpoint,
		PublicBaseURL: baseURL, OutputsJSON: string(encoded), AttemptID: attempt, ExpiresAt: now.Add(10 * time.Second)}
}

func TestPreparedViewerNormalizesFormatWithoutPreparingAnotherProtocol(t *testing.T) {
	// requested name → placement wire protocol, endpoint protocol (the canonical id), URL suffix.
	type want struct{ wire, protocol, suffix string }
	for requested, expected := range map[string]want{
		"WHEP": {"whep", "whep", "/whep/public"}, "wswebrtc": {"webrtc", "webrtc", "/webrtc/public"}, "mews": {"wsmp4", "wsmp4", "/public.mp4"},
		"raw_ws": {"raw_ws", "raw_ws", "/public.raw"}, "hss": {"smoothstreaming", "mss", "/Manifest"},
		"hls_cmaf": {"cmaf", "llhls", "/cmaf/public/index.m3u8"}, "mkv": {"mkv", "mkv", "/public.mkv"},
	} {
		canonical := expected.wire
		calls := 0
		response, err := ResolvePreparedLiveViewerEndpoint(t.Context(), viewerPreparerFunc(func(_ context.Context, req ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
			calls++
			if req.Protocol != canonical {
				t.Errorf("requested %s prepared as %s", requested, req.Protocol)
			}
			return preparedViewer(t, req), nil
		}), ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: requested}, "")
		if err != nil || calls != 1 || response.GetPrimary().GetProtocol() != expected.protocol {
			t.Fatalf("format %s: %v, %v, calls=%d", requested, response, err, calls)
		}
		if !strings.HasSuffix(response.GetPrimary().GetUrl(), expected.suffix) && !strings.Contains(response.GetPrimary().GetUrl(), expected.suffix+"?") {
			t.Errorf("format %s primary %s is not its own format", requested, response.GetPrimary().GetUrl())
		}
		if len(response.Primary.Outputs) < 6 {
			t.Errorf("format %s reduced Mist's output catalog: %v", canonical, response.Primary.Outputs)
		}
		if response.Primary.Outputs[playbackformat.OutputKey(mist.FormatID(expected.protocol))].GetUrl() != response.Primary.GetUrl() {
			t.Errorf("format %s primary URL differs from its outputs entry %s", canonical, playbackformat.OutputKey(mist.FormatID(expected.protocol)))
		}
	}
}

func TestPreparedViewerSelectsNodeOnceAndReturnsFullMistCatalog(t *testing.T) {
	calls := 0
	var attemptID string
	response, err := ResolvePreparedLiveViewerEndpoint(context.Background(), viewerPreparerFunc(func(ctx context.Context, request ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		calls++
		if request.InternalName != "internal" || request.Location != nil || request.Protocol != mist.AutoPlaybackProtocol {
			t.Fatalf("unqualified viewer became protocol-specific: %+v", request)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Fatal("viewer preparation lost total deadline")
		}
		prepared := preparedViewer(t, request)
		attemptID = prepared.AttemptID
		return prepared, nil
	}), ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "live+internal", PlaybackID: "public"}, "")
	if err != nil || response.Primary.Protocol != "hls" || calls != 1 || len(response.Fallbacks) != 0 || len(response.Primary.Outputs) < 6 || response.Primary.ClusterId != "us" || response.Primary.BaseUrl != "https://edge.example/media" {
		t.Fatalf("prepared viewer response: %v, %v, calls=%d", response, err, calls)
	}
	for _, protocol := range []string{"HLS", "DASH", "HLS_CMAF", "MIST_WEBRTC", "WHEP", "MP4", "WEBM", "RAW_WS"} {
		if response.Primary.Outputs[protocol] == nil {
			t.Errorf("full Mist catalog omitted %s", protocol)
		}
	}
	// The destination reserved the live viewer under the attempt ID, so every
	// URL must present it for PLAY_REWRITE to activate that reservation.
	assertCarriesViewerSession(t, response.GetPrimary(), attemptID)
}

func TestPreparedViewerRejectsMismatchedOrAmbiguousOutcomes(t *testing.T) {
	for _, invalid := range []string{"error", "unavailable-explicit", "tenant", "object", "protocol", "generation", "expired", "url-scheme", "base", "refused", "node"} {
		t.Run(invalid, func(t *testing.T) {
			calls := 0
			response, err := ResolvePreparedLiveViewerEndpoint(context.Background(), viewerPreparerFunc(func(_ context.Context, request ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
				calls++
				result := preparedViewer(t, request)
				switch invalid {
				case "error":
					return result, errors.New("ambiguous preparation")
				case "unavailable-explicit":
					return result, balancer.ErrPlacementUnavailable
				case "tenant":
					result.TenantID = "foreign"
				case "object":
					result.ObjectID = "foreign"
				case "protocol":
					result.Protocol = "webrtc"
				case "generation":
					result.SourceGeneration = ""
				case "expired":
					result.ExpiresAt = time.Now().Add(-time.Second)
				case "url-scheme":
					result.Endpoint = "javascript://edge.example/public"
				case "base":
					result.PublicBaseURL = "https://user:secret@edge.example"
				case "refused":
					result.Outcome = balancer.PlacementFull
				case "node":
					result.NodeID = ""
				}
				return result, nil
			}), ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: "hls"}, "")
			if err == nil || response != nil || calls != 1 {
				t.Fatalf("invalid result returned or retried: %v, %v, calls=%d", response, err, calls)
			}
		})
	}
	if ViewerPlacementLocation(math.NaN(), 0) != nil || ViewerPlacementLocation(0, math.Inf(1)) != nil || ViewerPlacementLocation(91, 0) != nil || ViewerPlacementLocation(0, 0) == nil {
		t.Fatal("unknown/valid geography conflated")
	}
}

func TestPreparedViewerAcceptsEveryLiveRuntimeName(t *testing.T) {
	for _, runtimeName := range []string{"internal", "live+internal", "pull+internal"} {
		observed := ""
		response, err := ResolvePreparedLiveViewerEndpoint(t.Context(), viewerPreparerFunc(func(_ context.Context, req ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
			observed = req.InternalName
			return preparedViewer(t, req), nil
		}), ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: runtimeName, PlaybackID: "public", Protocol: "hls"}, "")
		if err != nil || observed != "internal" || response.GetPrimary().GetNodeId() == "" {
			t.Fatalf("%s prepared as %q: %v, %v", runtimeName, observed, response, err)
		}
	}
}

func TestPreparedDVRViewerUsesRecordingAuthority(t *testing.T) {
	resolution := &ContentResolution{ContentType: "dvr", ContentId: "recording-public", InternalName: "dvr+recording-internal",
		ArtifactID: "recording-id", ArtifactHash: "recording-hash", TenantId: "tenant", StreamId: "parent-stream"}
	var attemptID string
	resp, err := ResolvePreparedDVRViewerEndpoint(t.Context(), viewerPreparerFunc(func(_ context.Context, req ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		if req.StreamID != "" || req.ArtifactID != "recording-id" || req.ArtifactHash != "recording-hash" || req.InternalName != "recording-internal" || req.PlaybackID != "recording-public" {
			t.Fatalf("recording identity replaced by parent: %+v", req)
		}
		result := preparedViewer(t, req)
		result.ObjectID = sharedauthority.ArtifactAuthorityID("recording-id")
		attemptID = result.AttemptID
		return result, nil
	}), resolution, "hls", nil)
	if err != nil || resp.GetMetadata().GetContentType() != "dvr" || resp.GetMetadata().GetStreamId() != "parent-stream" {
		t.Fatalf("DVR response %v: %v", resp, err)
	}
	assertCarriesViewerSession(t, resp.GetPrimary(), attemptID)
}

// A prepared playback of any object is one playback session, the attempt ID its destination
// prepared under, and every URL presents it as Mist's session token.
func assertCarriesViewerSession(t *testing.T, endpoint *sharedpb.ViewerEndpoint, session string) {
	t.Helper()
	if session == "" || mist.ViewerSessionID(endpoint.GetUrl()) != session {
		t.Errorf("URL %q does not carry the playback session %q", endpoint.GetUrl(), session)
	}
	for key, output := range endpoint.GetOutputs() {
		if mist.ViewerSessionID(output.GetUrl()) != session {
			t.Errorf("output %s URL %q does not carry the playback session %q", key, output.GetUrl(), session)
		}
	}
}

func TestPreparedViewerRefusesAmbiguousObjectIdentity(t *testing.T) {
	for _, request := range []ViewerPlacementRequest{
		{TenantID: "tenant", StreamID: "stream", InternalName: "dvr+recording", PlaybackID: "recording-public"},
		{TenantID: "tenant", InternalName: "internal", PlaybackID: "public", Protocol: "hls"},
		{TenantID: "tenant", StreamID: "stream", ArtifactHash: "hash", InternalName: "internal", PlaybackID: "public", Protocol: "hls"},
		{TenantID: "tenant", ArtifactHash: "hash", InternalName: "internal", PlaybackID: "public", Protocol: "hls"},
	} {
		calls := 0
		_, err := ResolvePreparedLiveViewerEndpoint(t.Context(), viewerPreparerFunc(func(_ context.Context, req ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
			calls++
			return preparedViewer(t, req), nil
		}), request, "")
		if err == nil || calls != 0 {
			t.Fatalf("ambiguous identity reached preparation: %+v, %v, calls=%d", request, err, calls)
		}
	}
}

type storedMediaPermitterFunc func(context.Context, ViewerPlacementRequest) (ViewerPlacementPermission, error)

func (fn storedMediaPermitterFunc) PermitViewer(ctx context.Context, req ViewerPlacementRequest) (ViewerPlacementPermission, error) {
	return fn(ctx, req)
}

func TestStoredMediaPlacementKeepsStorageOrderAndDropsRefusedDestinations(t *testing.T) {
	nodes := []state.ArtifactNodeInfo{
		{NodeID: "warm-a", ClusterID: "us"},
		{NodeID: "refused", ClusterID: "private"},
		{NodeID: "warm-b", ClusterID: "us"},
	}
	deps := &PlaybackDependencies{StoredMediaPlacement: storedMediaPermitterFunc(func(_ context.Context, req ViewerPlacementRequest) (ViewerPlacementPermission, error) {
		if req.ArtifactHash != "hash-1" || req.StreamID != "" || req.InternalName != "internal" || req.PlaybackID != "public" || req.Protocol != mist.AutoPlaybackProtocol {
			t.Fatalf("stored media placement lost its signed identity: %+v", req)
		}
		return ViewerPlacementPermission{ObjectID: "artifact:1", SourceGeneration: "artifact:digest", ExpiresAt: time.Now().Add(time.Minute),
			Destinations: []ViewerPlacementDestination{{ClusterID: "us", NodeID: "warm-b"}, {ClusterID: "us", NodeID: "warm-a"}}}, nil
	})}

	permitted, err := enforceStoredMediaPlacement(t.Context(), deps, "tenant", "vod+internal", "public", "hash-1", nodes)
	if err != nil {
		t.Fatal(err)
	}
	// Policy decides eligibility; storage affinity still decides the order.
	if len(permitted) != 2 || permitted[0].NodeID != "warm-a" || permitted[1].NodeID != "warm-b" {
		t.Fatalf("policy reordered or dropped permitted storage candidates: %+v", permitted)
	}
}

func enforceStoredMediaPlacement(ctx context.Context, deps *PlaybackDependencies, tenantID, internalName, playbackID, artifactHash string, nodes []state.ArtifactNodeInfo) ([]state.ArtifactNodeInfo, error) {
	permitted, _, err := placeStoredMedia(ctx, deps, tenantID, internalName, playbackID, artifactHash, nodes, "", nil)
	return permitted, err
}

func TestStoredMediaPlacementPreparesPreferredCellWithoutLocalCopy(t *testing.T) {
	for _, scenario := range []string{"cold remote", "no local nodes", "explicit mp4", "preparation refused", "wrong object", "expired permission"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			var attemptID string
			deps := &PlaybackDependencies{
				StoredMediaPlacement: storedMediaPermitterFunc(func(_ context.Context, request ViewerPlacementRequest) (ViewerPlacementPermission, error) {
					if request.ArtifactHash != "hash" || request.StreamID != "" || request.InternalName != "internal" || request.PlaybackID != "public" {
						t.Fatalf("incorrect artifact identity: %+v", request)
					}
					permission := ViewerPlacementPermission{ObjectID: "artifact:1", SourceGeneration: "generation", ExpiresAt: time.Now().Add(10 * time.Second),
						Destinations: []ViewerPlacementDestination{{ClusterID: "us", NodeID: "us-edge"}}}
					if scenario == "expired permission" {
						permission.ExpiresAt = time.Now().Add(-time.Second)
					}
					return permission, nil
				}),
				StoredMediaPreparer: viewerPreparerFunc(func(_ context.Context, request ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
					calls++
					wantProtocol := mist.AutoPlaybackProtocol
					if scenario == "explicit mp4" {
						wantProtocol = "mp4"
					}
					if request.ArtifactHash != "hash" || request.StreamID != "" || request.Protocol != wantProtocol {
						t.Fatalf("remote preparation lost artifact identity: %+v", request)
					}
					prepared := preparedViewer(t, request)
					attemptID = prepared.AttemptID
					prepared.ObjectID = "artifact:1"
					if scenario == "wrong object" {
						prepared.ObjectID = "artifact:other"
					}
					if scenario == "preparation refused" {
						return prepared, balancer.ErrPlacementUnavailable
					}
					return prepared, nil
				}),
			}
			var requested mist.FormatID
			if scenario == "explicit mp4" {
				requested = mist.FormatMP4
			}
			nodes := []state.ArtifactNodeInfo{{NodeID: "eu-edge", ClusterID: "eu"}}
			if scenario == "no local nodes" {
				nodes = nil
			}
			local, endpoint, err := placeStoredMedia(t.Context(), deps, "tenant", "vod+internal", "public", "hash", nodes, requested, nil)
			if scenario == "cold remote" || scenario == "no local nodes" || scenario == "explicit mp4" {
				if err != nil || len(local) != 0 || endpoint.GetNodeId() != "us-edge" || endpoint.GetClusterId() != "us" || calls != 1 {
					t.Fatalf("preferred remote serving failed: %+v %+v %v calls=%d", local, endpoint, err, calls)
				}
				for _, protocol := range []string{"HLS", "MP4", "WEBM"} {
					output := endpoint.Outputs[protocol]
					if output == nil || !output.GetCapabilities().GetSupportsSeek() {
						t.Fatalf("stored media lost seek-capable %s output", protocol)
					}
				}
				assertCarriesViewerSession(t, endpoint, attemptID)
			} else if !errors.Is(err, ErrStoredMediaPlacementUnavailable) || endpoint != nil || len(local) != 0 {
				t.Fatalf("failed preparation exposed an endpoint: %+v %+v %v", local, endpoint, err)
			}
		})
	}
}

func TestStoredMediaPlacementRefusalIsNotAMissingArtifact(t *testing.T) {
	nodes := []state.ArtifactNodeInfo{{NodeID: "warm-a", ClusterID: "private"}}
	for _, permitter := range []ViewerPlacementPermitter{
		storedMediaPermitterFunc(func(context.Context, ViewerPlacementRequest) (ViewerPlacementPermission, error) {
			return ViewerPlacementPermission{Destinations: []ViewerPlacementDestination{{ClusterID: "us", NodeID: "other"}}}, nil
		}),
		storedMediaPermitterFunc(func(context.Context, ViewerPlacementRequest) (ViewerPlacementPermission, error) {
			return ViewerPlacementPermission{}, errors.New("policy unavailable")
		}),
	} {
		deps := &PlaybackDependencies{StoredMediaPlacement: permitter}
		permitted, err := enforceStoredMediaPlacement(t.Context(), deps, "tenant", "internal", "public", "hash-1", nodes)
		if !errors.Is(err, ErrStoredMediaPlacementUnavailable) || permitted != nil {
			t.Fatalf("refused stored media did not surface as a placement refusal: %+v, %v", permitted, err)
		}
	}
}

func TestStoredMediaPlacementWithoutAnInstalledPolicyLeavesCandidates(t *testing.T) {
	nodes := []state.ArtifactNodeInfo{{NodeID: "warm-a", ClusterID: "us"}}
	permitted, err := enforceStoredMediaPlacement(t.Context(), &PlaybackDependencies{}, "tenant", "internal", "public", "hash-1", nodes)
	if err != nil || len(permitted) != 1 {
		t.Fatalf("uninstalled policy changed stored media candidates: %+v, %v", permitted, err)
	}
}

// Once a replica has installed the serving policy it must never serve stored
// media unfiltered again. A cleared permitter is a broken enforcing replica, not
// a return to legacy routing, so it refuses rather than falling open.
func TestStoredMediaPlacementRefusesOnceRequiredEvenWithNoPermitter(t *testing.T) {
	nodes := []state.ArtifactNodeInfo{{NodeID: "warm-a", ClusterID: "us"}}
	deps := &PlaybackDependencies{StoredMediaPlacementRequired: true}
	permitted, err := enforceStoredMediaPlacement(t.Context(), deps, "tenant", "internal", "public", "hash-1", nodes)
	if !errors.Is(err, ErrStoredMediaPlacementUnavailable) || permitted != nil {
		t.Fatalf("required policy fell open with no permitter installed: %+v, %v", permitted, err)
	}
}
