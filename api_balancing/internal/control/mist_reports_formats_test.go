package control

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/playbackformat"
	"frameworks/api_balancing/internal/state"
	"github.com/DATA-DOG/go-sqlmock"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// capturedMistCatalog is the catalog of a real MistServer with every output
// enabled, built from its own capabilities as Helmsman builds it.
func capturedMistCatalog(t *testing.T) (mist.PlaybackFormatCatalog, map[string]any) {
	t.Helper()
	data, err := os.ReadFile("../../../pkg/mist/testdata/mist-capabilities-b6dfe876e.json")
	if err != nil {
		t.Fatal(err)
	}
	var captured struct {
		Reported  map[string]any `json:"reported"`
		Inventory map[string]any `json:"inventory"`
	}
	if err = json.Unmarshal(data, &captured); err != nil {
		t.Fatal(err)
	}
	catalog, err := mist.BuildPlaybackFormatCatalog(captured.Reported, captured.Inventory)
	if err != nil || len(catalog) < 30 {
		t.Fatalf("captured catalog has %d formats: %v", len(catalog), err)
	}
	return catalog, captured.Reported
}

// cachedTrackLists are what this cell may hold of a stream's tracks. None of
// them may change what is offered.
var cachedTrackLists = map[string][]*ipcpb.StreamTrack{
	"none":           nil,
	"no codec":       {{TrackType: "video"}},
	"audio only":     {{TrackType: "audio", Codec: "AAC"}},
	"video only":     {{TrackType: "video", Codec: "H264"}},
	"metadata only":  {{TrackType: "meta", Codec: "JSON"}, {TrackType: "meta", Codec: "thumbvtt"}},
	"wrong codecs":   {{TrackType: "video", Codec: "theora"}, {TrackType: "audio", Codec: "DTS"}},
	"unknown codecs": {{TrackType: "video", Codec: "not-a-codec"}},
}

// requireEveryFormat asks for every format the node's Mist reports, by name and
// without one, and fails on a format that is refused, replaced or left out.
// vodOnly formats are left out of a live listing by Mist's own report.
func requireEveryFormat(t *testing.T, catalog mist.PlaybackFormatCatalog, live bool, resolve func(protocol string) (*sharedpb.ViewerEndpointResponse, error)) {
	t.Helper()
	requireListed := func(asked string, response *sharedpb.ViewerEndpointResponse) {
		t.Helper()
		for _, entry := range catalog {
			if live && entry.NoLive {
				continue
			}
			if response.GetPrimary().GetOutputs()[playbackformat.OutputKey(entry.Format)].GetUrl() == "" {
				t.Errorf("asked %q: %s is left out though Mist reports it", asked, entry.Format)
			}
		}
	}
	for _, entry := range catalog {
		response, err := resolve(string(entry.Format))
		if err != nil {
			t.Errorf("%s refused though Mist reports it: %v", entry.Format, err)
			continue
		}
		if got := response.GetPrimary().GetProtocol(); got != string(entry.Format) || response.GetPrimary().GetUrl() == "" {
			t.Errorf("%s answered as %q at %q", entry.Format, got, response.GetPrimary().GetUrl())
		}
		requireListed(string(entry.Format), response)
	}
	response, err := resolve("")
	if err != nil {
		t.Errorf("unpinned request refused: %v", err)
		return
	}
	requireListed("", response)
}

// Mist reports which protocols a node and a stream offer. Foghorn's own state
// of the stream never refuses one, replaces one or leaves one out.
func TestOwnStreamStateNeverRemovesAFormatMistReports(t *testing.T) {
	catalog, reported := capturedMistCatalog(t)
	encoded, err := json.Marshal(reported)
	if err != nil {
		t.Fatal(err)
	}
	const base = "https://edge.example/view"
	preparer := func(objectID string) ViewerPlacementPreparer {
		return viewerPreparerFunc(func(_ context.Context, request ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
			prepared := preparedViewer(t, ViewerPlacementRequest{TenantID: request.TenantID, StreamID: request.StreamID, PlaybackID: request.PlaybackID, Protocol: "hls"})
			prepared.ObjectID, prepared.Protocol, prepared.PublicBaseURL = objectID, request.Protocol, base
			prepared.Endpoint = playbackformat.Resolve(catalog, base, request.Protocol, request.PlaybackID)
			prepared.OutputsJSON, prepared.PlaybackFormats = string(encoded), catalog.Proto()
			return prepared, nil
		})
	}
	for name, tracks := range cachedTrackLists {
		for _, ended := range []bool{false, true} {
			label := name
			if ended {
				label += ", copy ended"
			}
			observe := func(t *testing.T) *state.StreamStateManager {
				sm := freshStateManager(t)
				if err := sm.UpdateStreamFromBuffer("live+internal", "internal", "copy", "tenant", "FULL", "", tracks...); err != nil {
					t.Fatal(err)
				}
				sm.UpdateTrackList("internal", "copy", "tenant", "", tracks...)
				if ended {
					sm.SetOffline("internal", "copy")
				}
				return sm
			}
			t.Run("live/"+label, func(t *testing.T) {
				observe(t)
				requireEveryFormat(t, catalog, true, func(protocol string) (*sharedpb.ViewerEndpointResponse, error) {
					return ResolvePreparedLiveViewerEndpoint(t.Context(), preparer(sharedauthority.LiveStreamAuthorityID("stream")),
						ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: protocol}, "")
				})
			})
			t.Run("dvr/"+label, func(t *testing.T) {
				observe(t)
				resolution := &ContentResolution{ContentType: "dvr", ContentId: "public", InternalName: "dvr+internal", ArtifactID: "recording",
					ArtifactHash: "hash", TenantId: "tenant", StreamId: "parent"}
				requireEveryFormat(t, catalog, true, func(protocol string) (*sharedpb.ViewerEndpointResponse, error) {
					return ResolvePreparedDVRViewerEndpoint(t.Context(), preparer(sharedauthority.ArtifactAuthorityID("recording")), resolution, protocol, nil)
				})
			})
		}
	}
}

// The track summary stored with an artifact is Foghorn's own state too.
func TestStoredTrackSummaryNeverRemovesAFormatMistReports(t *testing.T) {
	catalog, reported := capturedMistCatalog(t)
	previousLocalCluster := GetLocalClusterID()
	t.Cleanup(func() { SetLocalClusterID(previousLocalCluster) })
	SetLocalClusterID("c1")
	AddPlatformSharedCluster("c1")
	for name, summary := range map[string]string{
		"none": "", "empty": "[]", "unreadable": "{", "audio only": `[{"type":"audio","codec":"AAC"}]`,
		"metadata only": `[{"type":"meta","codec":"JSON"}]`, "wrong": `[{"type":"video","codec":"theora"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			sm := freshStateManager(t)
			t.Cleanup(sm.Shutdown)
			lat, lon := 52.0, 5.0
			sm.SetNodeInfoWithPlaybackFormats("n1", "https://n1.example", true, &lat, &lon, "ams", "", reported, catalog.Proto())
			sm.TouchNode("n1", true)
			sm.SetNodeArtifacts("n1", []*ipcpb.StoredArtifact{{ClipHash: "hash"}}, state.ArtifactReportOrder{Fence: 1, Seq: 1})
			requireEveryFormat(t, catalog, false, func(protocol string) (*sharedpb.ViewerEndpointResponse, error) {
				database, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = database.Close() }()
				mock.ExpectQuery(`FROM foghorn.artifacts\s+WHERE artifact_hash = \$1`).WithArgs("hash", "vod", "tenant").
					WillReturnRows(sqlmock.NewRows([]string{
						"internal_name", "status", "duration_seconds", "size_bytes", "created_at",
						"format", "storage_location", "sync_status", "has_thumbnails", "authoritative_cluster", "thumbnail_serving_cluster", "tracks_json",
					}).AddRow("asset", "ready", int64(60), int64(9000), nil, "mp4", "s3", "synced", false, "c1", "", summary))
				return ResolveArtifactPlaybackWithIdentity(t.Context(), &PlaybackDependencies{DB: database, LocalClusterID: "c1", AllowPlatformSharedPlayback: true, Protocol: protocol}, "public",
					&commodorepb.ResolveArtifactPlaybackIDResponse{Found: true, ArtifactHash: "hash", InternalName: "asset", TenantId: "tenant", ContentType: "vod", OriginClusterId: "c1"})
			})
		})
	}
}

// A format the node's Mist does not report is refused as not offered, never as
// an outage.
func TestFormatMistDoesNotReportIsNotOffered(t *testing.T) {
	request := ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: "flac"}
	missing := viewerPreparerFunc(func(_ context.Context, request ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		prepared := preparedViewer(t, ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", PlaybackID: "public", Protocol: "hls"})
		prepared.Protocol = request.Protocol
		return prepared, nil
	})
	if _, err := ResolvePreparedLiveViewerEndpoint(t.Context(), missing, request, ""); !errors.Is(err, ErrPlaybackFormatNotOffered) {
		t.Fatalf("prepared node without the format: %v", err)
	}
	refused := viewerPreparerFunc(func(context.Context, ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		return balancer.PlacementPreparationResult{}, errors.Join(balancer.ErrPlacementUnavailable, balancer.ErrPlacementProtocolNotOffered)
	})
	if _, err := ResolvePreparedLiveViewerEndpoint(t.Context(), refused, request, ""); !errors.Is(err, ErrPlaybackFormatNotOffered) {
		t.Fatalf("no serving node offers the format: %v", err)
	}
}
