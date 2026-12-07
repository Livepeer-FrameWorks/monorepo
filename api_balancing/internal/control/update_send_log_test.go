package control

import (
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// logCheckingStream records, at the moment of each send, the update log
// entries written so far.
type logCheckingStream struct {
	fakeControlStream
	hook       *logrustest.Hook
	logsAtSend []*logrus.Entry
}

func (s *logCheckingStream) Send(msg *ipcpb.ControlMessage) error {
	for _, entry := range s.hook.AllEntries() {
		if entry.Message == updateSendLogMessage {
			s.logsAtSend = append(s.logsAtSend, entry)
		}
	}
	return s.fakeControlStream.Send(msg)
}

func TestUpdateSendIsLoggedBeforeTheSend(t *testing.T) {
	const packageURL = "https://releases.example/mist-v2-linux-amd64.tgz?token=secret"
	for _, component := range []string{"mist", "caddy"} {
		t.Run(component, func(t *testing.T) {
			ensureRegistry(t)
			setCommandRelay(t, &CommandRelay{instanceID: "foghorn-a"})
			logger, hook := logrustest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			registry.log = logger
			stream := &logCheckingStream{hook: hook}
			installConn("node-1", &conn{stream: stream, fence: 7, release: make(chan struct{}), mistRequestLogin: true})
			update := &ipcpb.DesiredStateUpdate{
				ClusterId: "cluster-a", NodeId: "node-1", TargetRelease: "stable:v1.2.3",
				Components: []*ipcpb.DesiredComponent{{
					Component: component, Version: "v2", Checksum: "sha256:abc", ArtifactUrl: packageURL,
				}},
			}
			if err := SendLocalDesiredStateUpdate("node-1", "", update); err != nil {
				t.Fatal(err)
			}
			if len(stream.sent) != 1 || len(stream.logsAtSend) != 1 {
				t.Fatalf("sent %d, update log lines before the send %d; want one of each", len(stream.sent), len(stream.logsAtSend))
			}
			entry := stream.logsAtSend[0]
			for field, want := range map[string]any{
				"node_id": "node-1", "cluster_id": "cluster-a", "target_release": "stable:v1.2.3",
				"connection_fence": int64(7), "replica": "foghorn-a",
			} {
				if got := entry.Data[field]; got != want {
					t.Errorf("%s = %v, want %v", field, got, want)
				}
			}
			components, _ := entry.Data["components"].([]string)
			if len(components) != 1 || !strings.HasPrefix(components[0], component+" v2 sha256:abc url-sha256:") {
				t.Errorf("components = %q, want the name, version, checksum and a hash of the package URL", components)
			}
			for field, value := range entry.Data {
				if text, _ := value.(string); strings.Contains(text, "releases.example") {
					t.Errorf("%s carries the package URL: %q", field, text)
				}
			}
			if text, _ := entry.String(); strings.Contains(text, "token=secret") {
				t.Errorf("the log line carries the package URL: %s", text)
			}
		})
	}
}
