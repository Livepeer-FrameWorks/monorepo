package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
)

// A manifest that names no budget leaves the one an operator set through the
// API alone. An explicit zero, on the node or as the default, resets it.
func TestManifestWritesOnlyTheBudgetItNames(t *testing.T) {
	for name, tc := range map[string]struct {
		manifest, node string
		want           *int
	}{
		"unset":                {},
		"manifest budget":      {manifest: "bandwidth_mbps: 2000\n", want: new(2000)},
		"manifest reset":       {manifest: "bandwidth_mbps: 0\n", want: new(0)},
		"node reset over 2000": {manifest: "bandwidth_mbps: 2000\n", node: "    bandwidth_mbps: 0\n", want: new(0)},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "edge.yaml")
			content := "version: v1\ntype: edge\nroot_domain: example.com\npool_domain: edge.example.com\nemail: ops@example.com\n" +
				tc.manifest + "nodes:\n  - name: edge-1\n    ssh: root@edge-1.example.com\n    subdomain: edge-1\n" + tc.node
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			manifest, err := inventory.LoadEdgeWithHosts(path, "")
			if err != nil {
				t.Fatal(err)
			}
			got := manifest.Nodes[0].ResolvedBandwidthMbps(manifest.BandwidthMbps)
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("budget = %v, want %v", got, tc.want)
			}
			reached := errors.New("control plane reached")
			commit := manifestCapacityCommit(io.Discard, func(context.Context) (fwcfg.Context, *controlplane.Resolver, func(), error) {
				return fwcfg.Context{}, nil, nil, reached
			}, "cell", manifest.Nodes[0], manifest)
			if (commit != nil) != (tc.want != nil) {
				t.Fatalf("capacity write planned = %t, want %t", commit != nil, tc.want != nil)
			}
			if commit != nil && !errors.Is(commit(t.Context()), reached) {
				t.Fatal("the planned write does not reach the control plane")
			}
		})
	}
}
