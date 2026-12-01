package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"frameworks/api_sidecar/internal/admission"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// No decision allows a peer on this host. The real clients must refuse it
// before they connect, for media, size probes and indexes, with and without
// the block cache.
func TestPeerOnThisHostGetsNoConnection(t *testing.T) {
	for name, decision := range map[string]admission.CacheDecision{"cached": admission.CacheToDisk, "passed through": admission.CacheMemoryOnly} {
		for _, request := range []struct{ method, file string }{
			{http.MethodGet, "abc.mp4"}, {http.MethodHead, "abc.mp4"}, {http.MethodGet, "abc.mp4.dtsh"}, {http.MethodHead, "abc.mp4.dtsh"},
		} {
			t.Run(name+" "+request.method+" "+request.file, func(t *testing.T) {
				var hits atomic.Int32
				peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					_, _ = io.WriteString(w, "media")
				}))
				defer peer.Close()
				for _, size := range []uint64{0, 5} {
					resolver := &fakeResolver{out: map[string]*ResolveResult{"vod/abc": {
						State:        ipcpb.AssetState_ASSET_STATE_PLAYABLE,
						PeerRelayURL: peer.URL + "/abc.mp4", PeerRelayDtshURL: peer.URL + "/abc.mp4.dtsh",
						PeerRelayGrantID: "grant", ExpectedSizeBytes: size, URLTTLSeconds: 60,
					}}}
					relay := mount(t, New(Options{BasePath: t.TempDir(), Admitter: &fakeAdmitter{decision: decision}, Resolver: resolver, BlockSize: 16}))
					req, err := http.NewRequestWithContext(t.Context(), request.method, relay.URL+"/internal/artifact/vod/"+request.file, nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := http.DefaultClient.Do(req)
					if err == nil {
						body, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if strings.Contains(string(body), "media") || strings.Contains(string(body), peer.URL) {
							t.Errorf("size %d: response %d %q came from the peer or names it", size, resp.StatusCode, body)
						}
					}
					relay.Close()
				}
				if got := hits.Load(); got != 0 {
					t.Fatalf("the peer got %d requests, want none", got)
				}
			})
		}
	}
}
