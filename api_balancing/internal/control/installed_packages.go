package control

import (
	"context"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SendInstalledPackages tells the node's Helmsman which packages of its release
// it runs, so that it completes the records of the installed files. It sends
// only on a connection this replica holds, and the same packages once per
// connection. One that could not be sent is sent on the next call.
func SendInstalledPackages(nodeID string, components []*ipcpb.DesiredComponent) {
	if registry == nil || len(components) == 0 {
		return
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return
	}
	packages := &ipcpb.InstalledPackages{Components: components}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(packages)
	list := string(raw)
	if last := c.installedPackages.Load(); err == nil && last != nil && *last == list {
		return
	}
	if err == nil {
		err = sendOnConnBounded(context.Background(), nodeID, c, &ipcpb.ControlMessage{
			SentAt:  timestamppb.Now(),
			Payload: &ipcpb.ControlMessage_InstalledPackages{InstalledPackages: packages},
		}, 5*time.Second)
	}
	if err != nil {
		if registry.log != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).Warn("Installed packages not sent")
		}
		return
	}
	c.installedPackages.Store(&list)
}
