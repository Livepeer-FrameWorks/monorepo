package federation

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A serving preparation carries the selected node's catalog, so the viewer
// side advertises from the same catalog placement resolved against, and a
// receipt whose catalog no longer matches the node is not reused.
func TestMediaServePreparationCarriesTheNodePlaybackFormats(t *testing.T) {
	f, reader, _ := configuredFixture(t, "pull", "rtsp://upstream.example/live", []string{"us"})
	f.pair.Object.Authority.PlaybackId = "public-playback"
	f.query.SourceGeneration = generationFor(t, reader, configuredAuthority(t, f))
	f.snapshot.Nodes[0].PlaybackFormats = mist.PlaybackFormatCatalog{
		{Format: mist.FormatHLS, Connector: "HLS", URL: "http://HOST:8080/hls/$/index.m3u8"},
		{Format: mist.FormatMP3, Connector: "MP3", URL: "http://HOST:8080/$.mp3"},
	}
	runtime, request := mediaServeFixture(t, f)

	prepared, err := runtime.Reconcile(context.Background(), request, PlacementReceipt{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog, ok := mist.PlaybackFormatCatalogFromProto(prepared.GetPlaybackFormats())
	if !ok || len(catalog) != 2 {
		t.Fatalf("preparation catalog = %+v (decoded %v)", prepared.GetPlaybackFormats(), ok)
	}
	if _, ok := catalog.Lookup(mist.FormatMP3); !ok {
		t.Fatalf("preparation lost the node's MP3 entry: %+v", catalog)
	}
	if err := runtime.Revalidate(context.Background(), request, PlacementReceipt{Response: prepared}); err != nil {
		t.Fatalf("unchanged catalog refused: %v", err)
	}
	f.snapshot.Nodes[0].PlaybackFormats = f.snapshot.Nodes[0].PlaybackFormats[:1]
	if err := runtime.Revalidate(context.Background(), request, PlacementReceipt{Response: prepared}); err == nil {
		t.Fatal("receipt reused after the node's catalog changed")
	}
}
