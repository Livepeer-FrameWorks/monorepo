package control

import (
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestInstalledPackagesAreSentOncePerConnection(t *testing.T) {
	stream := &fakeControlStream{}
	t.Cleanup(SetupTestRegistry("edge-1", stream))
	send := func(checksum string) {
		t.Helper()
		SendInstalledPackages("edge-1", []*ipcpb.DesiredComponent{{Component: "mist", Version: "v2", Checksum: checksum}})
	}
	send("sha256:aa")
	send("sha256:aa")
	if len(stream.sent) != 1 || stream.sent[0].GetInstalledPackages().GetComponents()[0].GetChecksum() != "sha256:aa" {
		t.Fatalf("sent %v, want the packages once", stream.sent)
	}
	send("sha256:bb")
	if len(stream.sent) != 2 {
		t.Fatalf("sent %d messages, want changed packages sent again", len(stream.sent))
	}
	installConn("edge-1", &conn{stream: stream, rawNodeID: "edge-1", release: make(chan struct{})})
	send("sha256:bb")
	if len(stream.sent) != 3 {
		t.Fatalf("sent %d messages, want the packages again on a new connection", len(stream.sent))
	}
	SendInstalledPackages("on-another-replica", []*ipcpb.DesiredComponent{{Component: "mist"}})
}
