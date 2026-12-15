package state

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type recordingNodeRepo struct {
	rehydrateNodeRepo
	rows map[string]NodeRecord
}

func (r *recordingNodeRepo) UpsertNodeOutputs(_ context.Context, nodeID, baseURL, outputsJSON, playbackFormatsJSON string) error {
	r.rows[nodeID] = NodeRecord{NodeID: nodeID, BaseURL: baseURL, OutputsJSON: outputsJSON, PlaybackFormatsJSON: playbackFormatsJSON, LastUpdated: time.Now()}
	return nil
}

func (r *recordingNodeRepo) ListAllNodes(context.Context) ([]NodeRecord, error) {
	out := make([]NodeRecord, 0, len(r.rows))
	for _, row := range r.rows {
		out = append(out, row)
	}
	return out, nil
}

// A node's typed catalog is stored next to its outputs, survives a restart,
// and takes precedence over the outputs map. A node that sent no catalog is
// read through the legacy adapter; one that sent an empty catalog offers
// nothing.
func TestNodePlaybackFormatsArePersistedAndRehydrated(t *testing.T) {
	const outputs = `{"HTTP":"http://HOST:8080/$.html","HLS":"http://HOST:8080/hls/$/index.m3u8"}`
	typed := &commonpb.PlaybackFormatCatalog{Formats: []*commonpb.PlaybackFormat{
		{Format: string(mist.FormatMP3), Connector: "MP3", Url: "http://HOST:8080/$.mp3"},
	}}
	repo := &recordingNodeRepo{rows: map[string]NodeRecord{}}
	writer := NewStreamStateManager()
	t.Cleanup(writer.Shutdown)
	writer.ConfigurePolicies(PoliciesConfig{NodeRepo: repo})
	for nodeID, formats := range map[string]*commonpb.PlaybackFormatCatalog{"typed": typed, "legacy": nil, "empty": {}} {
		if err := writer.ApplyNodeLifecycle(context.Background(), &ipcpb.NodeLifecycleUpdate{
			NodeId: nodeID, BaseUrl: "https://" + nodeID + ".example/view/", OutputsJson: outputs, IsHealthy: true, PlaybackFormats: formats,
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label string, sm *StreamStateManager) {
		t.Helper()
		for nodeID, want := range map[string][]mist.FormatID{
			"typed":  {mist.FormatMP3},
			"legacy": {mist.FormatMistHTML, mist.FormatHLS},
			"empty":  nil,
		} {
			ns := sm.GetNodeState(nodeID)
			if ns == nil {
				t.Fatalf("%s: node %s missing", label, nodeID)
			}
			got := ns.NodePlaybackFormats()
			if len(got) != len(want) {
				t.Errorf("%s: %s catalog = %+v, want %v", label, nodeID, got, want)
				continue
			}
			for _, id := range want {
				if _, ok := got.Lookup(id); !ok {
					t.Errorf("%s: %s catalog lacks %s: %+v", label, nodeID, id, got)
				}
			}
		}
	}
	check("live", writer)
	if repo.rows["legacy"].PlaybackFormatsJSON != "" {
		t.Errorf("node without a catalog stored %q", repo.rows["legacy"].PlaybackFormatsJSON)
	}

	reader := NewStreamStateManager()
	t.Cleanup(reader.Shutdown)
	reader.ConfigurePolicies(PoliciesConfig{NodeRepo: repo})
	if err := reader.Rehydrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("rehydrated", reader)
}
