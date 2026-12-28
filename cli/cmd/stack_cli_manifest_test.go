package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/sourcedir"

	fwcfg "frameworks/cli/internal/config"
)

// The stack scenarios run the real CLI with the context scripts/stack/cli-context.sh
// writes. These tests load that context's manifests the way a cluster command
// does and check that every stack script's cluster command writes the cluster
// context first.

func stackRepoPath(t *testing.T, name string) string {
	t.Helper()
	packageDir := sourcedir.Package(t)
	return filepath.Join(filepath.Dir(filepath.Dir(packageDir)), name)
}

// writeStackCLIContext sources cli-context.sh with a stub CLI binary, runs
// then (a shell snippet) and points this process at the context it wrote.
func writeStackCLIContext(t *testing.T, then string) string {
	t.Helper()
	state := t.TempDir()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "bin", "cli"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `. "$STACK_LIB_DIR/cli-context.sh" || exit 1` + "\n" + then
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"STACK_STATE_DIR="+state,
		"STACK_SLOT=1",
		"STACK_REPO="+repo,
		"STACK_LIB_DIR="+stackRepoPath(t, "scripts/stack"),
		"STACK_BOSUN_GRPC_ADDR=bosun:19009",
		"SERVICE_TOKEN=stack-service-token",
		"GRPC_TLS_CA_PATH=/etc/frameworks/pki/ca.crt",
		"STACK_CLI_MANIFEST=",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cli-context.sh: %v\n%s", err, out)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "cli-xdg"))
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"FRAMEWORKS_MANIFEST", "FRAMEWORKS_GITOPS_DIR", "FRAMEWORKS_GITHUB_REPO"} {
		t.Setenv(k, "")
	}
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	return state
}

func TestStackCLIClusterContextLoadsAsClusterManifest(t *testing.T) {
	state := writeStackCLIContext(t, `stack_cli_cluster_context "$STACK_STATE_DIR/work" demo-media`)
	rc, err := resolveClusterManifest(newClusterEdgesRolloutStatusCmd())
	if err != nil {
		t.Fatalf("cluster edges rollout status cannot load the stack cluster context's manifest: %v", err)
	}
	defer rc.Cleanup()
	if want := filepath.Join(state, "work", "cli-manifest.yaml"); rc.ManifestPath != want {
		t.Fatalf("manifest path = %q, want %q", rc.ManifestPath, want)
	}
	if ids := rc.Manifest.AllClusterIDs(); !slices.Equal(ids, []string{"demo-media"}) {
		t.Fatalf("manifest clusters = %v, want [demo-media]", ids)
	}
	env, err := rc.SharedEnv()
	if err != nil {
		t.Fatal(err)
	}
	if env["SERVICE_TOKEN"] != "stack-service-token" {
		t.Fatalf("SERVICE_TOKEN from the manifest's env files = %q", env["SERVICE_TOKEN"])
	}
	cfg, err := fwcfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["stack"]
	if ctx.ClusterID != "demo-media" || ctx.Endpoints.FoghornGRPCAddr == "" {
		t.Fatalf("stack context: cluster_id=%q foghorn_grpc_addr=%q, want demo-media and cell A's Foghorn", ctx.ClusterID, ctx.Endpoints.FoghornGRPCAddr)
	}
	if got := ctx.Endpoints.BosunGRPCAddr; got != "bosun:19009" {
		t.Fatalf("stack context Bosun address = %q, want bosun:19009", got)
	}
	// The stack's gRPC listeners serve internal-CA leaves only.
	if !ctx.Endpoints.UseTLS || ctx.Endpoints.AllowInsecure || ctx.Endpoints.TLSCACert != "/etc/frameworks/pki/ca.crt" {
		t.Fatalf("stack context transport: use_tls=%t allow_insecure=%t tls_ca_cert=%q, want TLS verified by the internal CA",
			ctx.Endpoints.UseTLS, ctx.Endpoints.AllowInsecure, ctx.Endpoints.TLSCACert)
	}
}

// A command about media of cell B has to reach cell B's Foghorn.
func TestStackCLIClusterContextReachesTheNamedCell(t *testing.T) {
	writeStackCLIContext(t, `stack_cli_cluster_context "$STACK_STATE_DIR/work" demo-media-us b`)
	rc, err := resolveClusterManifest(newClusterEdgesRolloutStatusCmd())
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Cleanup()
	if svc := rc.Manifest.Services["foghorn-b"]; svc.Cluster != "demo-media-us" || svc.Host != "stack-b" {
		t.Fatalf("cell B's Foghorn entry = %+v", svc)
	}
	cfg, err := fwcfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["stack"]
	if ctx.ClusterID != "demo-media-us" || !strings.HasPrefix(ctx.Endpoints.FoghornGRPCAddr, "foghorn-b:") {
		t.Fatalf("stack context: cluster_id=%q foghorn_grpc_addr=%q, want demo-media-us and cell B's Foghorn", ctx.ClusterID, ctx.Endpoints.FoghornGRPCAddr)
	}
}

// The default stack manifest carries only the service token's env file; a
// cluster command refuses it, which is why cluster commands need the cluster
// context.
func TestStackCLIDefaultContextIsNoClusterManifest(t *testing.T) {
	writeStackCLIContext(t, "")
	_, err := resolveClusterManifest(newClusterEdgesRolloutStatusCmd())
	if err == nil || !strings.Contains(err.Error(), "cluster type requires at least one host") {
		t.Fatalf("resolve the default stack manifest for a cluster command: err = %v, want the CLI's missing-host refusal", err)
	}
}

func TestOperatorJWTContextWorksWithoutDeploymentSecrets(t *testing.T) {
	state := writeStackCLIContext(t, `stack_cli_cluster_context "$STACK_STATE_DIR/work" demo-media`)
	if err := os.Remove(filepath.Join(state, "work", "cli-auth.env")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FW_USER_TOKEN", "test-operator-session")
	ctx, err := operatorJWTControlContext()
	if err != nil || ctx.Auth.JWT != "test-operator-session" || ctx.Auth.ServiceToken != "" {
		t.Fatalf("operator JWT context: bearer present=%t, service credential loaded=%t, error=%v", ctx.Auth.JWT != "", ctx.Auth.ServiceToken != "", err)
	}
}

// stackCLIClusterCommand matches a direct stack CLI invocation of a cluster
// subcommand.
var stackCLIClusterCommand = regexp.MustCompile(`(bin/cli"?|\$\{?CLI\}?"?)\s+(--context\s+\S+\s+)?cluster\s`)

// stackCLIExplicitManifest matches an invocation that names its manifest
// source itself instead of using the context's.
var stackCLIExplicitManifest = regexp.MustCompile(`--(manifest|gitops-dir|github-repo)[\s=]`)

func TestStackScriptsWriteClusterContextForClusterCommands(t *testing.T) {
	var files []string
	for _, pattern := range []string{"scripts/stack/*.sh", "scripts/stack/scenarios/*.sh"} {
		matches, err := filepath.Glob(stackRepoPath(t, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if len(files) == 0 {
		t.Fatal("no stack scripts found")
	}
	checked := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		writesContext := strings.Contains(text, "stack_cli_cluster_context ") || strings.Contains(text, "stack_cli_cell_a_context ")
		for i, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") || !stackCLIClusterCommand.MatchString(line) || stackCLIExplicitManifest.MatchString(line) {
				continue
			}
			checked++
			if !writesContext {
				t.Errorf("%s:%d runs a cluster command on the default stack manifest, which has no hosts; call stack_cli_cluster_context first: %s",
					strings.TrimPrefix(file, stackRepoPath(t, "")+string(filepath.Separator)), i+1, trimmed)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no stack cluster command found; the pattern no longer matches the scripts")
	}
}
