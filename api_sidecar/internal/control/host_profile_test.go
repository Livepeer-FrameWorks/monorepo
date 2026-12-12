package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/hostprofile"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/grpc"
)

// profileFoghorn sends the desired host profile right after a registration
// that announced host_profile, the way Foghorn's reconciler does.
type profileFoghorn struct {
	ipcpb.UnimplementedHelmsmanControlServer
	registered chan *ipcpb.Register
}

func (f *profileFoghorn) Connect(stream ipcpb.HelmsmanControl_ConnectServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	register := msg.GetRegister()
	f.registered <- register
	if register.GetHostProfile() {
		if err := stream.Send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_HostProfile{HostProfile: edgehostprofile.Desired()}}); err != nil {
			return err
		}
	}
	<-stream.Context().Done()
	return nil
}

// The whole path on one edge: Foghorn delivers the profile over the control
// stream, Helmsman spools it, the root helper applies it to the host, and the
// status Helmsman reports is what Foghorn's classifier counts as applied.
// Before the helper ran, the same report is never counted as applied.
func TestHostProfileTravelsFromFoghornThroughHelmsmanToTheHelperAndBack(t *testing.T) {
	dir := t.TempDir()
	spool := hostprofile.SpoolPath(filepath.Join(dir, "state"))
	statusPath := filepath.Join(dir, "host-profile", "status.json")
	t.Cleanup(hostprofile.ConfigureForTest(spool, statusPath, "linux", time.Now))

	lis := listenLoopback(t)
	foghorn := &profileFoghorn{registered: make(chan *ipcpb.Register, 4)}
	server := grpc.NewServer()
	ipcpb.RegisterHelmsmanControlServer(server, foghorn)
	go func() { _ = server.Serve(lis) }()
	runControlDialer(t, []string{lis.Addr().String()}, lis.Addr().String())
	t.Cleanup(server.Stop)

	select {
	case register := <-foghorn.registered:
		if !register.GetHostProfile() {
			t.Fatal("Register does not announce host_profile")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no Register")
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(spool); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Helmsman never spooled the profile Foghorn sent")
		}
		time.Sleep(20 * time.Millisecond)
	}

	desired := edgehostprofile.Desired().GetRevision()
	before := hostprofile.CurrentStatus()
	if got := edgehostprofile.Classify(desired, before); got != edgehostprofile.StateUnsupported {
		t.Fatalf("before the helper is installed Foghorn sees %s (%+v), want unsupported", got, before)
	}

	host := newIntegrationHost(t, filepath.Join(dir, "root"))
	result, err := hostprofile.Apply(context.Background(), host, spool, statusPath)
	if err != nil || result.Result != hostprofile.ResultApplied {
		t.Fatalf("helper: %+v err=%v", result, err)
	}
	after := hostprofile.CurrentStatus()
	if got := edgehostprofile.Classify(desired, after); got != edgehostprofile.StateApplied {
		t.Fatalf("after the helper applied it Foghorn sees %s (%+v), want applied", got, after)
	}
	if after.GetHelperVersion() == "" || after.GetAppliedRevision() != desired {
		t.Fatalf("report = %+v", after)
	}
	rangeText, err := os.ReadFile(filepath.Join(dir, "root", "proc/sys/net/ipv4/ip_local_port_range"))
	if err != nil || strings.TrimSpace(string(rangeText)) != "32768 60999" {
		t.Fatalf("host source-port range = %q (%v)", rangeText, err)
	}
}

// newIntegrationHost is a host directory with a wide source-port range and
// resolved running with multicast on.
func newIntegrationHost(t *testing.T, root string) hostprofile.Host {
	t.Helper()
	write := func(path, content string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/sys/net/ipv4/ip_local_port_range", "1024\t65535\n")
	write("proc/sys/net/ipv4/ip_local_reserved_ports", "\n")
	const header = "  sl  local_address rem_address   st\n"
	write("proc/net/udp", header+"   0: 00000000:14EB 00000000:0000 07\n")
	return hostprofile.Host{
		Root: root,
		Run: func(_ context.Context, name string, args ...string) error {
			if name+" "+strings.Join(args, " ") == "systemctl restart systemd-resolved" {
				write("proc/net/udp", header)
			}
			return nil
		},
		Lookup:         func(context.Context, string) error { return nil },
		Sleep:          func(time.Duration) {},
		Now:            time.Now,
		ResolverSettle: time.Second,
	}
}
