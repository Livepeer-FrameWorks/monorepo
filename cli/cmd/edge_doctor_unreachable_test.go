package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
)

// The doctor's edge checks list nodes from Quartermaster. When nothing serves
// the resolved Quartermaster address, each check must say so within seconds
// and name that address, instead of waiting out its RPC deadline and printing
// only "context deadline exceeded".
func TestDoctorEdgeChecksReportUnreachableQuartermasterQuickly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"FRAMEWORKS_MANIFEST", "FRAMEWORKS_GITOPS_DIR", "FRAMEWORKS_GITHUB_REPO"} {
		t.Setenv(k, "")
	}
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	_ = listener.Close()

	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "secrets.env"), []byte("SERVICE_TOKEN=stack-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "cluster.yaml")
	if err = os.WriteFile(manifestPath, []byte("version: v1\ntype: cluster\nprofile: dev\nenv_files:\n  - secrets.env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoints := fwcfg.DefaultEndpoints()
	endpoints.QuartermasterGRPCAddr = unreachable
	endpoints.AllowInsecure = true
	if err = fwcfg.Save(fwcfg.Config{
		Current: "stack",
		Contexts: map[string]fwcfg.Context{"stack": {
			Name:       "stack",
			Persona:    fwcfg.PersonaPlatform,
			AccessMode: fwcfg.AccessModeLocal,
			Endpoints:  endpoints,
			Gitops:     &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	rc := &resolvedCluster{Manifest: &inventory.Manifest{EnvFiles: []string{"secrets.env"}}, ManifestPath: manifestPath,
		Source: inventory.SourceContext, Persona: fwcfg.PersonaPlatform, ContextName: "stack"}

	checks := map[string]func(context.Context, *resolvedCluster) *health.CheckResult{
		"Edge config version":     doctorEdgeConfigVersions,
		"Edge bandwidth capacity": doctorEdgeCapacity,
		"Edge host facts":         doctorEdgeHostFacts,
		"Edge inventory":          doctorEdgeInventory,
	}
	type outcome struct {
		result  *health.CheckResult
		elapsed time.Duration
	}
	var mu sync.Mutex
	outcomes := map[string]outcome{}
	var wg sync.WaitGroup
	for name, check := range checks {
		wg.Go(func() {
			start := time.Now()
			result := check(context.Background(), rc)
			mu.Lock()
			outcomes[name] = outcome{result, time.Since(start)}
			mu.Unlock()
		})
	}
	wg.Wait()
	for name, o := range outcomes {
		if o.result.OK {
			t.Fatalf("%s: OK against an unreachable Quartermaster", name)
		}
		if o.elapsed > 10*time.Second {
			t.Errorf("%s: took %s against an unreachable Quartermaster (%s)", name, o.elapsed.Round(time.Second), o.result.Message)
		}
		if !strings.Contains(o.result.Message, unreachable) {
			t.Errorf("%s: message %q does not name the unreachable Quartermaster address %s", name, o.result.Message, unreachable)
		}
	}
}
