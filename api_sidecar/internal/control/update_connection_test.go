package control

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/grpc"
)

// updatingFoghorn gives each control connection to the test, which sends
// updates on it and ends it. It passes on every update result.
type updatingFoghorn struct {
	ipcpb.UnimplementedHelmsmanControlServer
	connections chan *updatingConnection
	results     chan updateResultOnConnection
}

type updatingConnection struct {
	number int
	stream ipcpb.HelmsmanControl_ConnectServer
	end    chan struct{}
}

type updateResultOnConnection struct {
	connection int
	msg        *ipcpb.ControlMessage
}

func (f *updatingFoghorn) Connect(stream ipcpb.HelmsmanControl_ConnectServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if msg.GetRegister() == nil {
		return errors.New("first message is not Register")
	}
	connection := &updatingConnection{stream: stream, end: make(chan struct{})}
	connection.number = nextUpdatingConnection()
	f.connections <- connection
	ended := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				ended <- err
				return
			}
			if msg.GetUpdateApplyResult() != nil {
				f.results <- updateResultOnConnection{connection.number, msg}
			}
		}
	}()
	select {
	case err := <-ended:
		return err
	case <-connection.end:
		return errors.New("the test ended this connection")
	}
}

var updatingConnections struct {
	sync.Mutex
	count int
}

func nextUpdatingConnection() int {
	updatingConnections.Lock()
	defer updatingConnections.Unlock()
	updatingConnections.count++
	return updatingConnections.count
}

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// artifactServer serves a small artifact, each path only once it is released.
type artifactServer struct {
	*httptest.Server
	requested chan string
	release   map[string]chan struct{}
}

const testArtifact = "not a program"

func startArtifactServer(t *testing.T, paths ...string) *artifactServer {
	t.Helper()
	s := &artifactServer{requested: make(chan string, 4), release: map[string]chan struct{}{}}
	for _, path := range paths {
		s.release[path] = make(chan struct{})
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requested <- r.URL.Path
		select {
		case <-s.release[r.URL.Path]:
			_, _ = w.Write([]byte(testArtifact))
		case <-r.Context().Done():
		}
	}))
	// A test that fails can leave a download waiting, and Close waits for it.
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s
}

// update names a component that no updater installs, so that applying it only
// downloads its artifact.
func (s *artifactServer) update(release, path string) *ipcpb.DesiredStateUpdate {
	sum := sha256.Sum256([]byte(testArtifact))
	return &ipcpb.DesiredStateUpdate{
		NodeId:        "edge-failover-test",
		TargetRelease: release,
		Components: []*ipcpb.DesiredComponent{{
			Component: "test-component", Version: "v1", ArtifactUrl: s.URL + path,
			Checksum: "sha256:" + hex.EncodeToString(sum[:]),
		}},
	}
}

// A component that has not changed anything ends with the connection that
// delivered its update, and so do the ones after it. The result still has each
// of them, in order, and arrives on a later connection. The next update is not
// held up.
func TestUpdateEndsWithItsConnectionBeforeItsFirstChange(t *testing.T) {
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", t.TempDir())
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	artifacts := startArtifactServer(t, "/first", "/later", "/second")
	foghorn := &updatingFoghorn{
		connections: make(chan *updatingConnection, 8),
		results:     make(chan updateResultOnConnection, 8),
	}
	lis := listenLoopback(t)
	server := grpc.NewServer()
	ipcpb.RegisterHelmsmanControlServer(server, foghorn)
	go func() { _ = server.Serve(lis) }()
	runControlDialer(t, []string{lis.Addr().String()}, lis.Addr().String())
	t.Cleanup(server.Stop)

	// Foghorn sends updates without a request id.
	send := func(connection *updatingConnection, update *ipcpb.DesiredStateUpdate) {
		t.Helper()
		if err := connection.stream.Send(&ipcpb.ControlMessage{
			Payload: &ipcpb.ControlMessage_DesiredStateUpdate{DesiredStateUpdate: update},
		}); err != nil {
			t.Fatal(err)
		}
	}

	first := await(t, foghorn.connections, "the first connection")
	update := artifacts.update("release-1", "/first")
	names := []string{"test-component", "later-component", "mist"}
	for _, name := range names[1:] {
		later := artifacts.update("release-1", "/later").GetComponents()[0]
		later.Component = name
		update.Components = append(update.Components, later)
	}
	send(first, update)
	if path := await(t, artifacts.requested, "the first download"); path != "/first" {
		t.Fatalf("downloaded %s first", path)
	}
	close(first.end)
	second := await(t, foghorn.connections, "the second connection")

	result := await(t, foghorn.results, "the first result")
	got := result.msg.GetUpdateApplyResult()
	if result.connection == first.number || result.msg.GetRequestId() != "" || got.GetTargetRelease() != "release-1" {
		t.Errorf("first result on connection %d, request id %q, release %q; want a later connection than %d, no request id, release-1",
			result.connection, result.msg.GetRequestId(), got.GetTargetRelease(), first.number)
	}
	if len(got.GetComponents()) != len(names) {
		t.Fatalf("first result %v, want every component", got)
	}
	for i, name := range names {
		component := got.GetComponents()[i]
		if component.GetComponent() != name || component.GetSuccess() || component.GetNotStarted() || !strings.Contains(component.GetDetail(), "context canceled") {
			t.Errorf("component %d: %v, want %s to fail because its update ended", i, component, name)
		}
	}

	send(second, artifacts.update("release-2", "/second"))
	if path := await(t, artifacts.requested, "the second download"); path != "/second" {
		t.Errorf("downloaded %s, want only /second", path)
	}
	close(artifacts.release["/second"])
	components := await(t, foghorn.results, "the second result").msg.GetUpdateApplyResult().GetComponents()
	if len(components) != 1 || !strings.Contains(components[0].GetDetail(), "unsupported component") {
		t.Errorf("second result %v, want it to reach the install step", components)
	}
}
