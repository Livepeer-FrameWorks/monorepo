package remoteaccess

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

func newTestManifest() *inventory.Manifest {
	return &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"central": {
				Name:        "central",
				ExternalIP:  "203.0.113.10",
				User:        "root",
				WireguardIP: "10.99.0.1",
			},
			"billing-host": {
				Name:       "billing-host",
				ExternalIP: "203.0.113.20",
				User:       "ops",
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Host: "central", GRPCPort: 19002},
			"commodore":     {Host: "central"},
			"purser":        {Host: "billing-host", GRPCPort: 19003},
			"orphan":        {Host: "missing-host"},
		},
	}
}

// fakeTunnel is a stand-in for ssh.Tunnel created without spawning ssh.
func fakeTunnel(localAddr string, remotePort int) *ssh.Tunnel {
	return &ssh.Tunnel{
		LocalAddr:  localAddr,
		RemoteHost: "127.0.0.1",
		RemotePort: remotePort,
	}
}

func TestSessionEndpointResolvesViaManifest(t *testing.T) {
	t.Parallel()
	sess, err := OpenSession(Options{
		Manifest:   newTestManifest(),
		SSHKeyPath: "/tmp/key",
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	// Replace the tunnel opener with a fake that records inputs.
	type call struct {
		host       string
		user       string
		key        string
		remotePort int
	}
	var calls []call
	port := 40000
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		calls = append(calls, call{
			host:       opts.Config.Address,
			user:       opts.Config.User,
			key:        opts.Config.KeyPath,
			remotePort: opts.RemotePort,
		})
		port++
		return fakeTunnel("127.0.0.1:"+itoa(port), opts.RemotePort), nil
	}

	ep, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err != nil {
		t.Fatalf("Endpoint(quartermaster): %v", err)
	}
	if !strings.HasPrefix(ep.DialAddr, "127.0.0.1:") {
		t.Errorf("DialAddr should bind to loopback; got %s", ep.DialAddr)
	}
	if ep.ServerName != "quartermaster.internal" {
		t.Errorf("ServerName = %q, want quartermaster.internal", ep.ServerName)
	}

	if got := len(calls); got != 1 {
		t.Fatalf("expected 1 ssh tunnel, got %d", got)
	}
	if calls[0].host != "203.0.113.10" || calls[0].user != "root" || calls[0].key != "/tmp/key" || calls[0].remotePort != 19002 {
		t.Errorf("tunnel call mismatch: %+v", calls[0])
	}
}

func TestSessionEndpointFallsBackToNextReplicaHost(t *testing.T) {
	t.Parallel()
	mf := newTestManifest()
	mf.Services["quartermaster"] = inventory.ServiceConfig{Hosts: []string{"central", "billing-host"}, GRPCPort: 19002}
	sess, _ := OpenSession(Options{Manifest: mf})
	t.Cleanup(func() { _ = sess.Close() })

	var tried []string
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		tried = append(tried, opts.Config.Address)
		if opts.Config.Address == "203.0.113.10" {
			return nil, errors.New("ssh: connect to host 203.0.113.10: no route to host")
		}
		return fakeTunnel("127.0.0.1:41000", opts.RemotePort), nil
	}

	ep, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err != nil {
		t.Fatalf("Endpoint with one unreachable replica host: %v", err)
	}
	if ep.DialAddr != "127.0.0.1:41000" {
		t.Fatalf("DialAddr = %q, want the second host's tunnel", ep.DialAddr)
	}
	if strings.Join(tried, ",") != "203.0.113.10,203.0.113.20" {
		t.Fatalf("tunnel attempts = %v, want first then second replica host", tried)
	}
}

func TestSessionEndpointReportsEveryReplicaHostFailure(t *testing.T) {
	t.Parallel()
	mf := newTestManifest()
	mf.Services["quartermaster"] = inventory.ServiceConfig{Hosts: []string{"central", "billing-host"}, GRPCPort: 19002}
	sess, _ := OpenSession(Options{Manifest: mf})
	t.Cleanup(func() { _ = sess.Close() })
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		return nil, errors.New("unreachable " + opts.Config.Address)
	}
	_, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err == nil || !strings.Contains(err.Error(), "203.0.113.10") || !strings.Contains(err.Error(), "203.0.113.20") {
		t.Fatalf("error = %v, want both hosts' failures", err)
	}
}

func TestSessionReusesTunnelForSameHostSamePort(t *testing.T) {
	t.Parallel()
	mf := newTestManifest()
	// Force commodore onto the same host+port as quartermaster so the tunnel
	// can be reused (commodore inherits the QM port via the default).
	commodore := mf.Services["commodore"]
	commodore.GRPCPort = 19002
	mf.Services["commodore"] = commodore

	sess, _ := OpenSession(Options{Manifest: mf})
	t.Cleanup(func() { _ = sess.Close() })

	port := 50000
	openCalls := 0
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		openCalls++
		port++
		return fakeTunnel("127.0.0.1:"+itoa(port), opts.RemotePort), nil
	}

	if _, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002}); err != nil {
		t.Fatalf("qm endpoint: %v", err)
	}
	if _, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "commodore", DefaultGRPCPort: 19002}); err != nil {
		t.Fatalf("commodore endpoint: %v", err)
	}
	if openCalls != 1 {
		t.Fatalf("expected 1 tunnel for two services on same host+port; got %d", openCalls)
	}
}

func TestSessionOpensSecondTunnelForDifferentPortOnSameHost(t *testing.T) {
	t.Parallel()
	mf := newTestManifest()
	// Quartermaster uses 19002 on "central"; reassign commodore to "central"
	// with a different port to exercise the per-host:port fallback tunnel.
	commodore := mf.Services["commodore"]
	commodore.Host = "central"
	commodore.GRPCPort = 19001
	mf.Services["commodore"] = commodore

	sess, _ := OpenSession(Options{Manifest: mf})
	t.Cleanup(func() { _ = sess.Close() })

	port := 60000
	var seenPorts []int
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		seenPorts = append(seenPorts, opts.RemotePort)
		port++
		return fakeTunnel("127.0.0.1:"+itoa(port), opts.RemotePort), nil
	}

	if _, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002}); err != nil {
		t.Fatalf("qm endpoint: %v", err)
	}
	if _, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "commodore", DefaultGRPCPort: 19001}); err != nil {
		t.Fatalf("commodore endpoint: %v", err)
	}
	if len(seenPorts) != 2 {
		t.Fatalf("expected 2 tunnels for 2 ports on same host; got %v", seenPorts)
	}
}

// TestSessionServerNameUsesInternalServiceDNS locks the production TLS
// invariant: service leaf certificates are issued for <service>.internal.
func TestSessionServerNameUsesInternalServiceDNS(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{Manifest: newTestManifest()})
	t.Cleanup(func() { _ = sess.Close() })

	port := 30000
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		port++
		return fakeTunnel("127.0.0.1:"+itoa(port), opts.RemotePort), nil
	}

	ep, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "purser", DefaultGRPCPort: 19003})
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if ep.ServerName == "" {
		t.Fatal("ServerName must not be empty for a tunneled endpoint")
	}
	if strings.HasPrefix(ep.ServerName, "127.0.0.1") || ep.ServerName == "localhost" {
		t.Fatalf("ServerName must not be a loopback name; got %q", ep.ServerName)
	}
	if ep.ServerName != "purser.internal" {
		t.Errorf("ServerName = %q, want purser.internal", ep.ServerName)
	}
}

// A per-cell entry (foghorn-eu) is served by a foghorn.internal leaf, so its
// target names that certificate rather than the entry key.
func TestSessionServerNameOverrideForPerCellEntry(t *testing.T) {
	t.Parallel()
	mf := newTestManifest()
	mf.Services["foghorn-eu"] = inventory.ServiceConfig{Host: "central", GRPCPort: 18019}
	sess, _ := OpenSession(Options{Manifest: mf})
	t.Cleanup(func() { _ = sess.Close() })
	var remotePort int
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		remotePort = opts.RemotePort
		return fakeTunnel("127.0.0.1:31001", opts.RemotePort), nil
	}

	ep, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "foghorn-eu", DefaultGRPCPort: 18019, ServerName: "foghorn.internal"})
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if ep.ServerName != "foghorn.internal" {
		t.Fatalf("ServerName = %q, want foghorn.internal", ep.ServerName)
	}
	if remotePort != 18019 {
		t.Fatalf("remote port = %d, want 18019", remotePort)
	}
}

func TestSessionInsecureEndpointOmitsServerName(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{
		Manifest:      newTestManifest(),
		AllowInsecure: true,
	})
	t.Cleanup(func() { _ = sess.Close() })

	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		return fakeTunnel("127.0.0.1:65000", opts.RemotePort), nil
	}

	ep, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "purser", DefaultGRPCPort: 19003})
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if !ep.Insecure {
		t.Error("AllowInsecure=true should propagate to Endpoint.Insecure")
	}
	if ep.ServerName != "" {
		t.Fatalf("ServerName = %q, want empty for insecure/plaintext endpoint", ep.ServerName)
	}
}

func TestSessionEndpointCachesPerService(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{Manifest: newTestManifest()})
	t.Cleanup(func() { _ = sess.Close() })

	calls := 0
	sess.openTunnel = func(_ context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		calls++
		return fakeTunnel("127.0.0.1:65001", opts.RemotePort), nil
	}

	ep1, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err != nil {
		t.Fatalf("first Endpoint: %v", err)
	}
	ep2, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err != nil {
		t.Fatalf("second Endpoint: %v", err)
	}
	if ep1 != ep2 {
		t.Errorf("expected cached endpoint; got %+v vs %+v", ep1, ep2)
	}
	if calls != 1 {
		t.Errorf("expected 1 tunnel open for cached service; got %d", calls)
	}
}

func TestSessionErrorPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		target  ServiceTarget
		wantSub string
	}{
		{"missing service", ServiceTarget{Name: "ghost", DefaultGRPCPort: 1}, "not in manifest"},
		{"empty name", ServiceTarget{}, "ServiceTarget.Name is required"},
		{"missing host record", ServiceTarget{Name: "orphan", DefaultGRPCPort: 1}, "host \"missing-host\" not in manifest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, _ := OpenSession(Options{Manifest: newTestManifest()})
			t.Cleanup(func() { _ = sess.Close() })
			_, err := sess.Endpoint(context.Background(), tc.target)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q; got %v", tc.wantSub, err)
			}
		})
	}
}

func TestSessionTunnelOpenerErrorPropagates(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{Manifest: newTestManifest()})
	t.Cleanup(func() { _ = sess.Close() })

	sess.openTunnel = func(_ context.Context, _ ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		return nil, errors.New("ssh dial refused")
	}

	_, err := sess.Endpoint(context.Background(), ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002})
	if err == nil || !strings.Contains(err.Error(), "ssh dial refused") {
		t.Fatalf("expected propagated tunnel error; got %v", err)
	}
}

func TestSessionCloseIsIdempotent(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{Manifest: newTestManifest()})
	if err := sess.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// itoa avoids strconv import noise in this otherwise-stdlib-light test file.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestTransportAvailabilityKeepsAuthorityFailuresTerminal(t *testing.T) {
	unreachable := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"direct dial", unreachable, true},
		{"permission error", syscall.EACCES, false},
		{"temporary DNS", &net.DNSError{Err: "temporary", IsTemporary: true}, true},
		{"SSH reset", &ssh.TunnelFailure{Diagnostic: "Connection reset by peer", Err: unreachable}, true},
		{"SSH temporary DNS", &ssh.TunnelFailure{Diagnostic: "Temporary failure in name resolution", Err: unreachable}, true},
		{"macOS timeout", &ssh.TunnelFailure{Diagnostic: "ssh: connect to host fleet port 22: Operation timed out", Err: unreachable}, true},
		{"macOS host down", &ssh.TunnelFailure{Diagnostic: "ssh: connect to host fleet port 22: Host is down", Err: unreachable}, true},
		{"SSH DNS missing", &ssh.TunnelFailure{Diagnostic: "ssh: Could not resolve hostname missing: nodename nor servname provided", Err: unreachable}, false},
		{"DNS missing", &net.DNSError{Err: "no such host", Name: "missing", IsNotFound: true}, false},
		{"SSH host down", &ssh.TunnelFailure{Diagnostic: "ssh: connect to host fleet port 22: No route to host", Err: unreachable}, true},
		{"SSH credentials", &ssh.TunnelFailure{Diagnostic: "Permission denied (publickey)", Err: unreachable}, false},
		{"SSH host key", &ssh.TunnelFailure{Diagnostic: "Host key verification failed", Err: unreachable}, false},
		{"all replicas down", errors.Join(unreachable, context.DeadlineExceeded), true},
		{"manifest failure", errors.Join(unreachable, errors.New("host is not in manifest")), false},
	} {
		if got := IsUnavailable(test.err); got != test.want {
			t.Errorf("%s availability=%v want%v", test.name, got, test.want)
		}
	}
}

// A session caches its tunnels for every later caller, so a tunnel must not
// end with the request that happened to open it: the ssh forwarder runs under
// the context the opener receives.
func TestSessionTunnelOutlivesTheRequestThatOpenedIt(t *testing.T) {
	t.Parallel()
	sess, _ := OpenSession(Options{Manifest: newTestManifest()})
	t.Cleanup(func() { _ = sess.Close() })
	var tunnelCtx context.Context
	sess.openTunnel = func(ctx context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error) {
		tunnelCtx = ctx
		return fakeTunnel("127.0.0.1:50101", opts.RemotePort), nil
	}
	request, finish := context.WithTimeout(context.Background(), time.Minute)
	if _, err := sess.Endpoint(request, ServiceTarget{Name: "quartermaster", DefaultGRPCPort: 19002}); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	finish()
	if tunnelCtx.Err() != nil {
		t.Fatalf("the cached tunnel ended with its opening request: %v", tunnelCtx.Err())
	}
	if _, ok := tunnelCtx.Deadline(); ok {
		t.Fatal("the cached tunnel inherited its opening request's deadline")
	}
}
