package hostprofile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// fakeHost is a host in a directory: /proc/sys and /proc/net are plain
// files, systemctl and name resolution are scripted.
type fakeHost struct {
	t        *testing.T
	root     string
	resolver struct {
		active bool
		// listeners are the multicast ports resolved holds while running
		// with multicast on; it drops them after a restart with the drop-in.
		listeners []int
		restarts  int
	}
	// otherListeners stay bound whatever resolved does.
	otherListeners []int
	// lookup decides each lookup; nil resolves everything.
	lookup  func(name string, restarts int) error
	lookups []string
	now     time.Time
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	f := &fakeHost{t: t, root: t.TempDir(), now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	f.resolver.active = true
	f.resolver.listeners = []int{mdnsPort, llmnrPort}
	f.write(portRangeProc, "1024\t65535\n")
	f.write(reservedPortProc, "\n")
	f.syncProcNet()
	return f
}

func (f *fakeHost) write(path, content string) {
	f.t.Helper()
	full := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, path))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *fakeHost) exists(path string) bool {
	_, err := os.Stat(filepath.Join(f.root, path))
	return err == nil
}

// syncProcNet renders /proc/net/udp and tcp from the bound ports.
func (f *fakeHost) syncProcNet() {
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	udp, tcp := header, header
	ports := slices.Clone(f.otherListeners)
	if f.resolver.active {
		ports = append(ports, f.resolver.listeners...)
	}
	for i, port := range ports {
		udp += "   " + string(rune('0'+i)) + ": 00000000:" + strings.ToUpper(hex4(port)) + " 00000000:0000 07 00000000:00000000 00:00000000 00000000   991        0 1\n"
		tcp += "   " + string(rune('0'+i)) + ": 00000000:" + strings.ToUpper(hex4(port)) + " 00000000:0000 0A 00000000:00000000 00:00000000 00000000   991        0 1\n"
	}
	f.write("/proc/net/udp", udp)
	f.write("/proc/net/tcp", tcp)
}

func hex4(port int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[port>>12&0xf], digits[port>>8&0xf], digits[port>>4&0xf], digits[port&0xf]})
}

func (f *fakeHost) host() Host {
	return Host{
		Root: f.root,
		Run: func(_ context.Context, name string, args ...string) error {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "systemctl is-active --quiet systemd-resolved":
				if f.resolver.active {
					return nil
				}
				return errors.New("inactive")
			case "systemctl restart systemd-resolved":
				f.resolver.restarts++
				f.resolver.active = true
				if f.exists(ResolverDropIn) && f.read(ResolverDropIn) == resolverDropInV {
					f.resolver.listeners = nil
				} else {
					f.resolver.listeners = []int{mdnsPort, llmnrPort}
				}
				f.syncProcNet()
				return nil
			}
			f.t.Fatalf("unexpected command %q", cmd)
			return nil
		},
		Lookup: func(_ context.Context, name string) error {
			f.lookups = append(f.lookups, name)
			if f.lookup == nil {
				return nil
			}
			return f.lookup(name, f.resolver.restarts)
		},
		Sleep:          func(d time.Duration) { f.now = f.now.Add(d) },
		Now:            func() time.Time { return f.now },
		ResolverSettle: 2 * time.Second,
	}
}

func (f *fakeHost) spool(profile *ipcpb.EdgeHostProfile, checkName string) string {
	f.t.Helper()
	path := filepath.Join(f.root, "state", spoolDirName, spoolFileName)
	data, err := encodeSpool(profile, checkName, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *fakeHost) statusPath() string { return filepath.Join(f.root, "status", "status.json") }

func (f *fakeHost) apply(spool string) HelperStatus {
	f.t.Helper()
	status, err := Apply(context.Background(), f.host(), spool, f.statusPath())
	if err != nil {
		f.t.Fatalf("Apply: %v", err)
	}
	onDisk, err := readHelperStatus(f.statusPath())
	if err != nil {
		f.t.Fatalf("status file: %v", err)
	}
	if onDisk.Result != status.Result || onDisk.AppliedRevision != status.AppliedRevision {
		f.t.Fatalf("status file %+v differs from the returned %+v", onDisk, status)
	}
	return status
}

// The prod doctor findings: a wide source-port range holding Helmsman's and
// Mist's ports, and resolved listening for LLMNR and mDNS. One helper run
// fixes both in place and records the revision.
func TestApplyConvergesTheHostTheProdDoctorFlagged(t *testing.T) {
	f := newFakeHost(t)
	profile := edgehostprofile.Desired()
	status := f.apply(f.spool(profile, "foghorn.example"))

	if status.Result != ResultApplied || status.AppliedRevision != profile.GetRevision() {
		t.Fatalf("status = %+v, want applied revision %d", status, profile.GetRevision())
	}
	if got := strings.Fields(f.read(portRangeProc)); !slices.Equal(got, []string{"32768", "60999"}) {
		t.Errorf("ip_local_port_range = %v", got)
	}
	reserved, err := parseReservedPorts(f.read(reservedPortProc))
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []uint32{18007, 18017, 18203} {
		if !slices.Contains(reserved, port) {
			t.Errorf("ip_local_reserved_ports %v lacks %d", reserved, port)
		}
	}
	dropIn := f.read(SysctlDropIn)
	for _, want := range []string{"net.ipv4.ip_local_port_range = 32768 60999", "net.ipv4.ip_local_reserved_ports = " + reservedPortsValue(profile.GetReservedPorts())} {
		if !strings.Contains(dropIn, want) {
			t.Errorf("sysctl drop-in lacks %q:\n%s", want, dropIn)
		}
	}
	if got := f.read(ResolverDropIn); got != resolverDropInV {
		t.Errorf("resolver drop-in = %q", got)
	}
	if f.resolver.restarts != 1 {
		t.Errorf("resolved restarted %d times, want 1", f.resolver.restarts)
	}
	if bound, _ := multicastPortsBound(f.host()); len(bound) != 0 {
		t.Errorf("multicast ports still bound: %v", bound)
	}
	if !slices.Contains(f.lookups, "foghorn.example") {
		t.Errorf("Foghorn's name was never resolved around the restart: %v", f.lookups)
	}

	// A second run with nothing to change restarts nothing.
	again := f.apply(f.spool(profile, "foghorn.example"))
	if again.Result != ResultApplied || f.resolver.restarts != 1 {
		t.Fatalf("idempotent run: status %+v, %d restarts", again, f.resolver.restarts)
	}
}

// Every write replaces the kernel's whole reserved-port list, and the later
// drop-in wins at boot, so on a mesh host the helper keeps the WireGuard port
// node_tuning reserves.
func TestApplyKeepsThePortsNodeTuningReserves(t *testing.T) {
	f := newFakeHost(t)
	f.write(NodeTuningDropIn, "net.ipv4.ip_local_port_range = 32768 60999\nnet.ipv4.ip_local_reserved_ports = 51820\n")
	profile := edgehostprofile.Desired()
	if status := f.apply(f.spool(profile, "")); status.Result != ResultApplied {
		t.Fatalf("status = %+v", status)
	}
	want := append(slices.Clone(profile.GetReservedPorts()), 51820)
	slices.Sort(want)
	reserved, err := parseReservedPorts(f.read(reservedPortProc))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reserved, want) {
		t.Errorf("ip_local_reserved_ports = %v, want %v", reserved, want)
	}
	if dropIn := f.read(SysctlDropIn); !strings.Contains(dropIn, "net.ipv4.ip_local_reserved_ports = "+reservedPortsValue(want)+"\n") {
		t.Errorf("sysctl drop-in drops node_tuning's port:\n%s", dropIn)
	}
}

func TestApplyWithoutSpoolRecordsTheHelperAndChangesNothing(t *testing.T) {
	f := newFakeHost(t)
	status := f.apply(filepath.Join(f.root, "state", spoolDirName, spoolFileName))
	if status.Result != ResultIdle || status.AppliedRevision != 0 || status.HelperVersion == "" {
		t.Fatalf("status = %+v", status)
	}
	if f.exists(SysctlDropIn) || f.exists(ResolverDropIn) || f.resolver.restarts != 0 {
		t.Fatal("a run without a profile changed the host")
	}
}

func TestApplyRestoresTheResolverPolicyWhenNameResolutionBreaks(t *testing.T) {
	f := newFakeHost(t)
	f.write(ResolverDropIn, "[Resolve]\nDNSSEC=no\n")
	f.lookup = func(_ string, restarts int) error {
		if restarts == 1 {
			return errors.New("no such host")
		}
		return nil
	}
	profile := edgehostprofile.Desired()
	status := f.apply(f.spool(profile, "foghorn.example"))

	if status.Result != ResultFailed || status.Reason != "resolution_failed" || status.AppliedRevision != 0 {
		t.Fatalf("status = %+v, want failed resolution_failed with nothing applied", status)
	}
	if !strings.Contains(status.Detail, "previous resolver policy restored") {
		t.Errorf("detail = %q", status.Detail)
	}
	if got := f.read(ResolverDropIn); got != "[Resolve]\nDNSSEC=no\n" {
		t.Errorf("resolver drop-in not restored: %q", got)
	}
	if f.resolver.restarts != 2 {
		t.Errorf("resolved restarted %d times, want 2 (apply, restore)", f.resolver.restarts)
	}
}

func TestApplyPostponesTheResolverRestartWhileResolutionAlreadyFails(t *testing.T) {
	f := newFakeHost(t)
	f.lookup = func(string, int) error { return errors.New("upstream down") }
	status := f.apply(f.spool(edgehostprofile.Desired(), "foghorn.example"))
	if status.Result != ResultFailed || status.Reason != "resolution_failed" {
		t.Fatalf("status = %+v", status)
	}
	if f.resolver.restarts != 0 {
		t.Fatalf("resolved restarted %d times while resolution already failed", f.resolver.restarts)
	}
	if f.exists(ResolverDropIn) {
		t.Fatal("the drop-in stays without the restart that would apply it")
	}
}

func TestApplyReportsAnotherMulticastResponderAfterTheRestart(t *testing.T) {
	f := newFakeHost(t)
	f.otherListeners = []int{mdnsPort}
	f.syncProcNet()
	status := f.apply(f.spool(edgehostprofile.Desired(), ""))
	if status.Result != ResultFailed || status.Reason != "listener_still_bound" || !strings.Contains(status.Detail, "5353") {
		t.Fatalf("status = %+v", status)
	}
	if f.read(ResolverDropIn) != resolverDropInV {
		t.Fatal("the correct resolver policy was rolled back")
	}
}

func TestApplyWritesTheDropInWithoutRestartingAnInactiveResolver(t *testing.T) {
	f := newFakeHost(t)
	f.resolver.active = false
	f.syncProcNet()
	status := f.apply(f.spool(edgehostprofile.Desired(), "foghorn.example"))
	if status.Result != ResultApplied || f.resolver.restarts != 0 || f.read(ResolverDropIn) != resolverDropInV {
		t.Fatalf("status %+v, %d restarts", status, f.resolver.restarts)
	}
}

func TestApplyRestoresSourcePortSettingsWhenTheKernelRefusesThem(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	f := newFakeHost(t)
	f.write(SysctlDropIn, "# older\n")
	f.write(reservedPortProc, "51820\n")
	// A read-only range file refuses the write the way the kernel refuses a
	// value with EINVAL, after the drop-in and the reservation were written.
	if err := os.Chmod(filepath.Join(f.root, portRangeProc), 0o444); err != nil {
		t.Fatal(err)
	}
	status := f.apply(f.spool(edgehostprofile.Desired(), ""))
	if status.Result != ResultFailed || status.Reason != "sysctl_failed" || !strings.Contains(status.Detail, "restored") {
		t.Fatalf("status = %+v", status)
	}
	if got := f.read(SysctlDropIn); got != "# older\n" {
		t.Errorf("sysctl drop-in not restored: %q", got)
	}
	if got := f.read(reservedPortProc); got != "51820\n" {
		t.Errorf("reserved ports not restored: %q", got)
	}
	if f.resolver.restarts != 0 || f.exists(ResolverDropIn) {
		t.Error("the resolver changed after the source-port step failed")
	}
}

func TestApplyRefusesARevisionBelowTheAppliedOne(t *testing.T) {
	f := newFakeHost(t)
	newer := edgehostprofile.Desired()
	newer.Revision = 5
	f.apply(f.spool(newer, ""))
	older := edgehostprofile.Desired()
	older.Revision = 4
	older.LocalPortRangeLow = 20000
	status := f.apply(f.spool(older, ""))
	if status.Result != ResultFailed || status.Reason != "older_revision" || status.AppliedRevision != 5 {
		t.Fatalf("status = %+v", status)
	}
	if got := strings.Fields(f.read(portRangeProc)); got[0] != "32768" {
		t.Fatalf("an older revision changed the range: %v", got)
	}
}

func TestApplyRefusesAnInvalidOrUnreadableSpool(t *testing.T) {
	f := newFakeHost(t)
	invalid := edgehostprofile.Desired()
	invalid.LocalPortRangeLow = 80
	status := f.apply(f.spool(invalid, ""))
	if status.Result != ResultFailed || status.Reason != "invalid_profile" {
		t.Fatalf("invalid profile: %+v", status)
	}

	spool := filepath.Join(f.root, "state", spoolDirName, spoolFileName)
	if err := os.WriteFile(spool, []byte(`{"profile": {"revision": 1, "unknown_field": true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if status = f.apply(spool); status.Result != ResultFailed || status.Reason != "invalid_spool" {
		t.Fatalf("unknown field: %+v", status)
	}

	// A symlink in place of the spool is never followed.
	secret := filepath.Join(f.root, "secret")
	f.write("/secret", "{}")
	if err := os.Remove(spool); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, spool); err != nil {
		t.Fatal(err)
	}
	if status = f.apply(spool); status.Result != ResultFailed || status.Reason != "invalid_spool" {
		t.Fatalf("symlinked spool: %+v", status)
	}
	if f.exists(SysctlDropIn) {
		t.Fatal("a refused spool changed the host")
	}
}

func TestParseReservedPortsReadsKernelRanges(t *testing.T) {
	got, err := parseReservedPorts("80,443,8000-8002\n")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []uint32{80, 443, 8000, 8001, 8002}) {
		t.Fatalf("got %v", got)
	}
	if _, err := parseReservedPorts("80,x"); err == nil {
		t.Fatal("accepted a malformed list")
	}
}

// The helper and node_tuning own the same resolver drop-in; a provisioning
// run must not flip what the helper wrote, or the other way round.
func TestResolverDropInMatchesNodeTuning(t *testing.T) {
	role, err := os.ReadFile("../../../ansible/collections/ansible_collections/frameworks/infra/roles/node_tuning/tasks/resolved.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(role)
	if !strings.Contains(text, "dest: "+ResolverDropIn) {
		t.Fatalf("node_tuning no longer writes %s", ResolverDropIn)
	}
	block := regexp.MustCompile(`content: \|\n((?:      .*\n)+)`).FindStringSubmatch(text)
	if block == nil {
		t.Fatal("no content block in node_tuning's resolved.yml")
	}
	var content strings.Builder
	for line := range strings.SplitSeq(strings.TrimRight(block[1], "\n"), "\n") {
		content.WriteString(strings.TrimPrefix(line, "      ") + "\n")
	}
	if content.String() != resolverDropInV {
		t.Fatalf("node_tuning writes %q, the helper %q", content.String(), resolverDropInV)
	}
}
