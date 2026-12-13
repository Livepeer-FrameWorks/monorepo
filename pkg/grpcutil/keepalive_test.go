package grpcutil

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

// A client that pings more often than the server's enforcement policy admits
// is answered with a too_many_pings GOAWAY, and so is one that pings without
// an open stream, which the policy does not permit.
func TestClientKeepalivesRespectServerEnforcementPolicy(t *testing.T) {
	t.Parallel()
	if serverKeepaliveEnforcement.MinTime != KeepaliveMinTime || serverKeepaliveEnforcement.PermitWithoutStream {
		t.Fatalf("server enforcement policy = %+v, want MinTime %s without PermitWithoutStream", serverKeepaliveEnforcement, KeepaliveMinTime)
	}
	for name, params := range map[string]keepalive.ClientParameters{
		"replica":        replicaClientKeepalive,
		"control stream": ControlStreamKeepalive(),
	} {
		if params.Time < KeepaliveMinTime {
			t.Errorf("%s keepalive pings every %s, below the server minimum %s", name, params.Time, KeepaliveMinTime)
		}
		if params.PermitWithoutStream {
			t.Errorf("%s keepalive pings without a stream; the server policy refuses that", name)
		}
	}
}

// Helmsman's control stream has to leave a Foghorn that died without closing
// its socket well inside a minute.
func TestControlStreamKeepaliveDetectsADeadPeerWithinHalfAMinute(t *testing.T) {
	t.Parallel()
	params := ControlStreamKeepalive()
	if params.Timeout <= 0 || params.Time+params.Timeout > 30*time.Second {
		t.Fatalf("control stream keepalive detects a dead peer after %s+%s, want at most 30s", params.Time, params.Timeout)
	}
}

// serverConstructors are the files that build each service's gRPC server.
var serverConstructors = map[string]string{
	"foghorn":       "api_balancing/internal/control/server.go",
	"commodore":     "api_control/internal/grpc/server.go",
	"purser":        "api_billing/internal/grpc/server.go",
	"periscope":     "api_analytics_query/internal/grpc/server.go",
	"quartermaster": "api_tenants/internal/grpc/server.go",
	"decklog":       "api_firehose/internal/grpc/server.go",
	"skipper":       "api_consultant/cmd/skipper/main.go",
	"deckhand":      "api_ticketing/cmd/deckhand/main.go",
	"lookout":       "api_incidents/cmd/lookout/main.go",
	"navigator":     "api_dns/cmd/navigator/main.go",
	"bosun":         "api_webhooks/cmd/bosun/main.go",
	"signalman":     "api_realtime/cmd/signalman/main.go",
}

// calls reports whether src calls the qualified function call, such as
// "grpc.NewServer(", and not one whose package name merely ends in it, such as
// "deckhandgrpc.NewServer(". A substring scan keeps the walk over every
// generated file in the tree fast under the race detector.
func calls(src []byte, call string) bool {
	needle := []byte(call)
	for i := 0; ; {
		at := bytes.Index(src[i:], needle)
		if at < 0 {
			return false
		}
		at += i
		if at == 0 || !isIdentByte(src[at-1]) {
			return true
		}
		i = at + len(needle)
	}
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// Every service builds its gRPC server through NewServer, and nothing else in
// the tree builds one or sets server keepalive options, so no server falls
// back to gRPC's default policy that answers the shared client keepalives
// with too_many_pings.
func TestEveryGRPCServerUsesTheSharedKeepalive(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	for service, path := range serverConstructors {
		src, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatalf("%s: read %s: %v", service, path, err)
		}
		if !calls(src, "grpcutil.NewServer(") {
			t.Errorf("%s: %s does not build its server with grpcutil.NewServer", service, path)
		}
	}

	// replicatest serves health replicas to this package's own tests and
	// cannot import it.
	allowed := map[string]bool{
		"pkg/grpcutil/keepalive.go":               true,
		"pkg/grpcutil/replicatest/replicatest.go": true,
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}
	for _, entry := range entries {
		module := filepath.Join(root, entry.Name())
		if _, statErr := os.Stat(filepath.Join(module, "go.mod")); statErr != nil {
			continue
		}
		if walkErr := filepath.WalkDir(module, func(path string, d fs.DirEntry, err error) error {
			return checkServerSource(t, root, allowed, path, d, err)
		}); walkErr != nil {
			t.Fatalf("walk %s: %v", module, walkErr)
		}
	}
}

func checkServerSource(t *testing.T, root string, allowed map[string]bool, path string, d fs.DirEntry, err error) error {
	t.Helper()
	if err != nil {
		return err
	}
	if d.IsDir() {
		if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "testdata" {
			return filepath.SkipDir
		}
		return nil
	}
	if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
		return nil
	}
	rel, _ := filepath.Rel(root, path)
	rel = filepath.ToSlash(rel)
	if allowed[rel] {
		return nil
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if calls(src, "grpc.NewServer(") {
		t.Errorf("%s builds a gRPC server with grpc.NewServer; use grpcutil.NewServer", rel)
	}
	if calls(src, "grpc.KeepaliveParams(") || calls(src, "grpc.KeepaliveEnforcementPolicy(") {
		t.Errorf("%s sets its own server keepalive option; grpcutil.NewServer owns it", rel)
	}
	if calls(src, "grpc.NewClient(") && !clientKeepaliveExempt[rel] {
		lines, scanErr := dialsWithoutClientKeepalive(rel, src)
		if scanErr != nil {
			t.Errorf("%s: %v", rel, scanErr)
		}
		for _, line := range lines {
			t.Errorf("%s:%d dials gRPC without a shared client keepalive; a peer that vanishes without closing its sockets keeps every RPC on that connection hanging until TCP gives up", rel, line)
		}
	}
	return nil
}

// dialsWithoutClientKeepalive returns the lines of src's grpc.NewClient calls
// whose enclosing top-level function applies no shared client keepalive. Dial
// options are built next to the dial, often into a slice the call spreads, so
// the function body is the unit the keepalive must appear in.
func dialsWithoutClientKeepalive(name string, src []byte) ([]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var lines []int
	for _, decl := range file.Decls {
		start, end := fset.Position(decl.Pos()).Offset, fset.Position(decl.End()).Offset
		body := src[start:end]
		if usesClientKeepalive(body) {
			continue
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "NewClient" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "grpc" {
				lines = append(lines, fset.Position(call.Pos()).Line)
			}
			return true
		})
	}
	return lines, nil
}

// clientKeepaliveExempt lists dials this scan cannot see a keepalive on. The
// Livepeer probe's connection lives for one bounded probe of a server outside
// FrameWorks, which does not admit our ping rate. Helmsman's control client
// takes ControlStreamKeepalive through controlKeepalive in endpoints.go, which
// api_sidecar's endpoints_keepalive_test.go asserts.
var clientKeepaliveExempt = map[string]bool{
	"api_network_observer/internal/providers/livepeer/probe.go": true,
	"api_sidecar/internal/control/client.go":                    true,
}

// usesClientKeepalive reports whether src applies one of this package's client
// keepalives. Without one, gRPC neither pings nor sets TCP_USER_TIMEOUT, so a
// connection to a silent peer stays READY, and keeps receiving RPCs, for the
// many minutes TCP retransmission takes to give up.
func usesClientKeepalive(src []byte) bool {
	for _, helper := range []string{"grpcutil.ReplicaClientKeepalive(", "grpcutil.ReplicaTarget(", "grpcutil.ControlStreamKeepalive("} {
		if calls(src, helper) {
			return true
		}
	}
	return false
}

// One file can dial twice, and a keepalive on one dial does not cover the
// other: the scan judges each grpc.NewClient call by the function that makes
// it.
func TestKeepaliveScanJudgesEachDial(t *testing.T) {
	t.Parallel()
	src := []byte(`package p

import (
	"google.golang.org/grpc"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

func withKeepalive(target string) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, grpcutil.ReplicaClientKeepalive())
}

func withoutKeepalive(target string) (*grpc.ClientConn, error) {
	opts := []grpc.DialOption{grpc.WithAuthority("x")}
	return grpc.NewClient(target, opts...)
}

func viaClosure(target string) (*grpc.ClientConn, error) {
	opts := []grpc.DialOption{grpcutil.ReplicaClientKeepalive()}
	dial := func() (*grpc.ClientConn, error) { return grpc.NewClient(target, opts...) }
	return dial()
}
`)
	lines, err := dialsWithoutClientKeepalive("p.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != 15 {
		t.Fatalf("dials without keepalive at lines %v, want only line 15", lines)
	}
}

// The client keepalive also sets TCP_USER_TIMEOUT to its Timeout, which is
// what bounds a unary RPC whose request a silent peer never acknowledges: the
// kernel drops the connection after Timeout and the next RPC goes to another
// replica. A dial without keepalive leaves both at the operating system's
// defaults.
func TestReplicaClientKeepaliveDropsASilentPeerWithinHalfAMinute(t *testing.T) {
	t.Parallel()
	params := replicaClientKeepalive
	if params.Timeout <= 0 || params.Time+params.Timeout > 45*time.Second {
		t.Fatalf("replica keepalive detects a dead peer after %s+%s, want at most 45s", params.Time, params.Timeout)
	}
}

// A replica client holds a health Watch open on every replica, idle while the
// replica stays healthy. Its pings must not get the connection closed with a
// too_many_pings GOAWAY, which gRPC's default policy (one ping per 5 minutes)
// sends on the fourth ping. gRPC never pings more often than every 10s, so
// the client and the server's minimum are halved from 30s and 15s; four pings
// then take 40s.
func TestServerAdmitsReplicaKeepaliveOnAnIdleStream(t *testing.T) {
	t.Parallel()
	client := replicaClientKeepalive
	client.Time = 10 * time.Second
	enforcement := serverKeepaliveEnforcement
	enforcement.MinTime = 5 * time.Second
	hold := 4*client.Time + 5*time.Second

	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := newServerWithEnforcement(enforcement)
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(client),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	watch, err := grpc_health_v1.NewHealthClient(conn).Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatalf("first health status: %v", err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := watch.Recv()
		ended <- err
	}()

	select {
	case err := <-ended:
		t.Fatalf("idle stream ended while the client pinged within the server policy: %v", err)
	case <-time.After(hold):
	}
	if state := conn.GetState(); state != connectivity.Ready {
		t.Fatalf("connection is %s after %s of pings, want READY", state, hold)
	}
}
