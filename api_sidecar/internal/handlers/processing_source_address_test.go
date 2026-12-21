package handlers

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

func remoteClipSourceJob(base, allowed string) *ipcpb.ProcessingJobRequest {
	return &ipcpb.ProcessingJobRequest{ArtifactHash: "clip", Params: map[string]string{
		"source_kind": "live", "source_stream_name": "live+show", "source_start_unix": "100", "source_stop_unix": "130",
		"source_base_url": base, "source_private_allowed": allowed,
	}}
}

// No decision allows a source node on this host. The download must refuse it
// before it connects.
func TestRemoteClipSourceOnThisHostGetsNoConnection(t *testing.T) {
	for _, allowed := range []string{"", "false", "true"} {
		var hits atomic.Int32
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, "media")
		}))
		h := &ProcessingJobHandler{storagePath: t.TempDir(), mistServerURL: "http://localhost:4242"}
		job := remoteClipSourceJob(source.URL+"/view", allowed)
		sourceURL := h.buildLocalProcessingSourceURL(job)
		_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), job, sourceURL)
		if _, probeErr := probeClipSourceTrackNumbers(t.Context(), processingSourceClient(job), sourceURL); probeErr == nil {
			t.Errorf("private allowed %q: the track probe worked", allowed)
		}
		if _, ok := headContentLength(t.Context(), processingSourceClient(job), sourceURL); ok {
			t.Errorf("private allowed %q: the size probe worked", allowed)
		}
		source.Close()
		if got := hits.Load(); err == nil || got != 0 {
			t.Errorf("private allowed %q: err = %v after %d requests, want an error and none", allowed, err, got)
		}
	}
}

func TestProcessingSourceClientFollowsTheDecision(t *testing.T) {
	const base = "https://edge-a.example/view"
	public, private := remoteSourceClients.For(false), remoteSourceClients.For(true)
	stored := remoteClipSourceJob(base, "true")
	stored.SourceUrl = "https://storage.example/source.mkv"
	for name, test := range map[string]struct {
		job  *ipcpb.ProcessingJobRequest
		want sourceClient
	}{
		"allowed":             {remoteClipSourceJob(base, "true"), private},
		"no decision":         {remoteClipSourceJob(base, ""), public},
		"another value":       {remoteClipSourceJob(base, "TRUE"), public},
		"own Mist":            {remoteClipSourceJob("", "true"), http.DefaultClient},
		"a source of its own": {stored, http.DefaultClient},
	} {
		if got := processingSourceClient(test.job); got != test.want {
			t.Errorf("%s: wrong client", name)
		}
	}
}

// Mist would read this URL itself, without an address check.
func TestOnlyClipsReadAnotherNode(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://localhost:4242"}
	job := remoteClipSourceJob("https://edge-a.example/view", "true")
	job.Params["source_kind"] = ""
	if got := h.buildLocalProcessingSourceURL(job); got != "" {
		t.Fatalf("source = %q, want none", got)
	}
}

// useRemoteSourceServer replaces the clip clients with new ones that have the
// same timeouts. Their dialer connects only to server, which is on loopback,
// and they trust its certificate: another node is only read over HTTPS.
func useRemoteSourceServer(t *testing.T, server *httptest.Server) {
	t.Helper()
	clients := noderelay.NewHTTPClients(remoteSourceTimeouts)
	for _, client := range []*noderelay.HTTPClient{clients.For(false), clients.For(true)} {
		field := reflect.ValueOf(client).Elem().FieldByName("transport")
		transport, ok := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface().(*http.Transport)
		if !ok {
			t.Fatal("the client has no transport")
		}
		t.Cleanup(transport.CloseIdleConnections)
		if server.TLS != nil {
			transport.TLSClientConfig.RootCAs = x509.NewCertPool()
			transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
		}
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != server.Listener.Addr().String() {
				return nil, errors.New("not the test server")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
	}
	previous := remoteSourceClients
	remoteSourceClients = clients
	t.Cleanup(func() { remoteSourceClients = previous })
}

// Another node's media is read over HTTPS only. A plain HTTP source base gets
// no connection, even where its address is allowed.
func TestRemoteClipSourceOverPlainHTTPGetsNoConnection(t *testing.T) {
	var hits atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "media")
	}))
	t.Cleanup(source.Close)
	useRemoteSourceServer(t, source)
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	job := remoteClipSourceJob(source.URL+"/view", "true")
	_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), job, h.buildLocalProcessingSourceURL(job))
	if err == nil || !strings.Contains(err.Error(), noderelay.ErrPlainHTTP.Error()) {
		t.Errorf("stage error = %v, want the plain HTTP refusal", err)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("the plain HTTP source got %d requests", got)
	}
}

// Only a job's stage timeout ends its clip download.
func TestClipSourceLimitsCoverTheStageTimeout(t *testing.T) {
	job := remoteClipSourceJob("https://edge-a.example/view", "")
	job.Params["source_stop_unix"] = "100000"
	longest := processingSourceStageTimeout(job)
	if longest != 15*time.Minute {
		t.Errorf("longest stage timeout = %v, want 15m", longest)
	}
	if remoteSourceTimeouts.ReadStall < longest || remoteSourceTimeouts.ResponseHeader < longest {
		t.Errorf("limits = %+v, want at least %v each", remoteSourceTimeouts, longest)
	}
}

func TestClipSourceMayPauseAfterItsHeaders(t *testing.T) {
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first ")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-time.After(2700 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "rest")
	}))
	t.Cleanup(source.Close)
	useRemoteSourceServer(t, source)
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	job := remoteClipSourceJob(source.URL+"/view", "")
	staged, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), job, h.buildLocalProcessingSourceURL(job))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(staged); err != nil || string(got) != "first rest" {
		t.Fatalf("staged %q, %v, want the whole source", got, err)
	}
}

func TestStageTimeoutEndsAStalledClipSource(t *testing.T) {
	ended := make(chan struct{})
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(ended)
	}))
	t.Cleanup(source.Close)
	useRemoteSourceServer(t, source)
	previous := stageTimeoutFor
	stageTimeoutFor = func(*ipcpb.ProcessingJobRequest) time.Duration { return 300 * time.Millisecond }
	t.Cleanup(func() { stageTimeoutFor = previous })
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	job := remoteClipSourceJob(source.URL+"/view", "")
	started := time.Now()
	_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), job, h.buildLocalProcessingSourceURL(job))
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("error = %v, want the stage timeout", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("the download ended after %v", took)
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("the connection stayed open")
	}
}

// The source node can belong to another tenant. A cut that keeps growing past
// what its length can hold is dropped and leaves nothing on this disk.
func TestRemoteClipSourceCannotFillTheDisk(t *testing.T) {
	previousRate, previousOverhead := remoteCutBytesPerSecond, remoteCutOverheadBytes
	remoteCutBytesPerSecond, remoteCutOverheadBytes = 1000, 1000 // 31000 bytes for the 30 s cut
	t.Cleanup(func() { remoteCutBytesPerSecond, remoteCutOverheadBytes = previousRate, previousOverhead })
	for _, tc := range []struct {
		size int
		ok   bool
	}{{31000, true}, {31001, false}, {4 << 20, false}} {
		source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = http.NewResponseController(w).Flush() // no Content-Length, like a live cut
			_, _ = w.Write(make([]byte, tc.size))
		}))
		useRemoteSourceServer(t, source)
		h := &ProcessingJobHandler{storagePath: t.TempDir()}
		job := remoteClipSourceJob(source.URL+"/view", "")
		_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), job, h.buildLocalProcessingSourceURL(job))
		source.Close()
		if (err == nil) != tc.ok {
			t.Errorf("%d bytes: error = %v, want accepted = %v", tc.size, err, tc.ok)
		}
		entries, readErr := os.ReadDir(h.storagePath + "/processing")
		if readErr != nil || (!tc.ok && len(entries) != 0) {
			t.Errorf("%d bytes: %d files left behind (%v)", tc.size, len(entries), readErr)
		}
	}
}
