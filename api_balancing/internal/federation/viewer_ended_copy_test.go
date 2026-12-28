package federation

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/playbackformat"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// liveCatalog is the catalog of a real MistServer with every output enabled,
// built from its own capabilities as Helmsman builds it.
func liveCatalog(t *testing.T) mist.PlaybackFormatCatalog {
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
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

type remoteViewers struct {
	now      time.Time // the clock of the path reader
	registry *livePathRegistry
	state    *state.StreamStateManager
	catalog  mist.PlaybackFormatCatalog
	resolve  func(protocol string) (*sharedpb.ViewerEndpointResponse, error)
}

// newRemoteViewers is a cell that holds no publisher: the stream is live in
// another cell, whose advertisement is in registry, and this cell's nodes
// relay it.
func newRemoteViewers(t *testing.T) *remoteViewers {
	t.Helper()
	v := &remoteViewers{state: state.ResetDefaultManagerForTests(), catalog: liveCatalog(t)}
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	f, reader, r := livePathFixture(t)
	v.registry = r
	f.now = time.Now()
	v.now = f.now
	f.pair.Tenant.ValidUntil, f.pair.Object.ValidUntil = f.now.Add(time.Minute), f.now.Add(time.Minute)
	f.pair.Object.Authority.PlaybackId = "public"
	f.inventory.ObservedAt = timestamppb.New(f.now)
	outputs := map[string]any{"HLS": "http://HOST:8080/hls/$/index.m3u8"}
	for i := range f.snapshot.Nodes {
		node := &f.snapshot.Nodes[i]
		node.MetricsObservedAt, node.LastHeartbeat, node.OutputsObservedAt = f.now, f.now, f.now
		node.Outputs, node.PlaybackFormats = outputs, v.catalog
	}
	v.advertise("source-generation", 9007199254740993)
	encoded, err := json.Marshal(outputs)
	if err != nil {
		t.Fatal(err)
	}
	rpc := placementRPCFixture{query: f.discovery.QueryPlacementCandidates,
		prepare: func(_ context.Context, req *placementpb.PreparePlacementRequest) (*placementpb.Preparation, error) {
			host := "https://" + req.GetNodeId() + ".example"
			answer := preparationWireResponse(req)
			answer.Endpoint = playbackformat.Resolve(v.catalog, host, req.GetQuery().GetProtocol(), "public")
			answer.PublicBaseUrl, answer.OutputsJson, answer.PlaybackFormats = host, string(encoded), v.catalog.Proto()
			return answer, nil
		}}
	resolver := &ViewerPlacementResolver{Authority: f.discovery.Authority, Source: &MediaPlacementPaths{Push: reader},
		Router: (PlacementTransport{LocalCellID: "us-cell", Local: rpc}).Router()}
	v.resolve = func(protocol string) (*sharedpb.ViewerEndpointResponse, error) {
		return control.ResolvePreparedLiveViewerEndpoint(t.Context(), resolver, control.ViewerPlacementRequest{
			TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: protocol}, "")
	}
	return v
}

func (v *remoteViewers) advertise(generation string, revision int64) {
	now := v.now.Unix()
	location := v.registry.entry.Locations["eu-cell"]
	location.AdTimestamp = now
	location.EdgeCandidates = append([]control.EdgeCandidate(nil), location.EdgeCandidates...)
	edge := &location.EdgeCandidates[0]
	edge.SourceGeneration, edge.SourceRevision = generation, revision
	edge.SourceObservedAt, edge.DTSCObservedAt = now, now
	v.registry.entry.Locations["eu-cell"] = location
}

// report applies a LIVE_TRACK_LIST as Mist sends it.
func (v *remoteViewers) report(t *testing.T, node, tracksJSON string) {
	t.Helper()
	trigger, err := mist.ParseTriggerToProtobuf(mist.TriggerLiveTrackList, []byte("live+internal\n"+tracksJSON+"\n"), node, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	v.state.UpdateTrackList("internal", node, "tenant", "", trigger.GetTrackList().GetTracks()...)
}

// endingCopyTrackLists are the lists of a relay whose upstream ended: Mist
// erases the idle media tracks one at a time and never erases metadata tracks.
var endingCopyTrackLists = []string{
	`{"video_H264":{"codec":"H264","type":"video"},"audio_AAC":{"codec":"AAC","type":"audio"},"audio_opus":{"codec":"opus","type":"audio"},"video_JPEG":{"codec":"JPEG","type":"video"},"meta_thumbvtt":{"codec":"thumbvtt","type":"meta"},"meta_JSON":{"codec":"JSON","type":"meta"}}`,
	`{"audio_opus":{"codec":"opus","type":"audio"},"video_JPEG":{"codec":"JPEG","type":"video"},"meta_thumbvtt":{"codec":"thumbvtt","type":"meta"},"meta_JSON":{"codec":"JSON","type":"meta"}}`,
	`{"video_JPEG":{"codec":"JPEG","type":"video"},"meta_thumbvtt":{"codec":"thumbvtt","type":"meta"},"meta_JSON":{"codec":"JSON","type":"meta"}}`,
	`{"meta_thumbvtt":{"codec":"thumbvtt","type":"meta"},"meta_JSON":{"codec":"JSON","type":"meta"}}`,
}

// A relay in this cell loses its upstream and its tracks expire one by one.
// Whatever it reported last, and however it went, viewers here must still get
// every format while the publisher in the other cell is live.
func TestEndedCopyNeverDecidesTheFormatsOfALiveStream(t *testing.T) {
	for _, end := range []string{"still-draining", "stream-end", "absent-from-snapshot", "edge-died"} {
		t.Run(end, func(t *testing.T) {
			v := newRemoteViewers(t)
			requireFormats := func(moment string) {
				t.Helper()
				for _, protocol := range []string{"hls", "llhls", "dash", "whep", "mp4", "rtmp", ""} {
					if response, err := v.resolve(protocol); err != nil || response.GetPrimary().GetUrl() == "" {
						t.Errorf("%s: format %q refused while the publisher is live: %v", moment, protocol, err)
					}
				}
			}
			requireFormats("before any copy exists")
			v.state.UpdateNodeStats("internal", "node-00", 1, 1, 0, 0, true)
			for _, tracks := range endingCopyTrackLists {
				v.report(t, "node-00", tracks)
				requireFormats("while the copy loses its tracks")
			}
			switch end {
			case "stream-end":
				v.state.SetOfflineForRuntime("internal", "node-00", "live+internal")
			case "absent-from-snapshot":
				v.state.ReconcileNodeStreamPresence("node-00", map[string]struct{}{})
			}
			requireFormats("after the copy went")
			v.advertise("next-generation", 9007199254740994)
			requireFormats("after the publisher came back")
		})
	}
}
