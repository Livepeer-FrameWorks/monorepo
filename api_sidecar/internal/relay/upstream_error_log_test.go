package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"frameworks/api_sidecar/internal/admission"
)

const testSignature = "X-Amz-Signature=0123abcd"

func dropConnection(w http.ResponseWriter, _ *http.Request) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func relayForSignedSource(t *testing.T, kind, hash string, decision admission.CacheDecision, upstream http.HandlerFunc) *Server {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	return newTestServer(t, t.TempDir(), decision, &fakeResolver{out: map[string]*ResolveResult{kind + "/" + hash: {
		State:             ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL: up.URL + "/o?" + testSignature,
		ExpectedSizeBytes: 4096,
		URLTTLSeconds:     60,
	}}}, nil)
}

// A block whose upstream never answers leaves a trace: the reader may be gone by the time the fill ends, so
// nothing else tells that storage kept the block back.
func TestBlockFetchWithoutAnAnswerIsLogged(t *testing.T) {
	for name, decision := range map[string]admission.CacheDecision{"disk": admission.CacheToDisk, "memory": admission.CacheMemoryOnly} {
		t.Run(name, func(t *testing.T) {
			withUpstreamBounds(t, testUpstreamBounds)
			asked := make(chan struct{}, 1)
			s := relayForSignedSource(t, "vod", "silent", decision, func(_ http.ResponseWriter, r *http.Request) {
				select {
				case asked <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			})
			logger, hook := logrustest.NewNullLogger()
			s.logger = logger
			ts := mount(t, s)
			defer ts.Close()

			_, _, _, _ = getWithin(t, ts.URL+"/internal/artifact/vod/silent.mkv", "bytes=0-", 100*time.Millisecond)
			<-asked
			s.fills.wg.Wait()

			var warned []*logrus.Entry
			for _, e := range hook.AllEntries() {
				if e.Level == logrus.WarnLevel && e.Data["block_idx"] == int64(0) {
					warned = append(warned, e)
				}
			}
			if len(warned) != 1 {
				t.Fatalf("%d warnings for the block storage kept back, want 1: %v", len(warned), hook.AllEntries())
			}
			if line, err := warned[0].String(); err != nil || strings.Contains(line, testSignature) {
				t.Fatalf("the warning carries the presigned query (err %v): %s", err, line)
			}
		})
	}
}

// The noted failure becomes the job's error, which leaves the node. A presigned URL's query is a credential.
func TestProcessingInputFailureNamesNoPresignedQuery(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			withUpstreamBounds(t, testUpstreamBounds)
			const hash = "signedinput"
			s := relayForSignedSource(t, "upload", hash, admission.CacheToDisk, dropConnection)
			ts := mount(t, s)
			defer ts.Close()
			TakeProcessingInputFailure(hash)
			t.Cleanup(func() { TakeProcessingInputFailure(hash) })

			req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+"/internal/artifact/upload/"+hash+".mp4", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("User-Agent", "MistServer/test")
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			reason, ok := TakeProcessingInputFailure(hash)
			if !ok {
				t.Fatal("a dropped storage connection was not noted")
			}
			if strings.Contains(reason, testSignature) {
				t.Fatalf("the noted failure carries the presigned query: %s", reason)
			}
		})
	}
}
