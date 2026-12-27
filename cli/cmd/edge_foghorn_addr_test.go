package cmd

import (
	"testing"

	"frameworks/cli/pkg/inventory"
)

// A pinned list reaches FOGHORN_CONTROL_ADDR with every instance; without a
// pin the edge gets the cell's Foghorn name, which resolves to every instance.
func TestEdgeManifestNodeFoghornAddrRendersEveryInstance(t *testing.T) {
	t.Parallel()
	pinned := inventory.EdgeNode{
		Name:        "fw-stg-edge-eu",
		FoghornAddr: " 192.168.10.17:18029, 192.168.10.18:18029,192.168.10.19:18029 ",
	}
	if got, want := edgeManifestNodeFoghornAddr(pinned, "staging.frameworks.network", "staging-media-eu"), "192.168.10.17:18029,192.168.10.18:18029,192.168.10.19:18029"; got != want {
		t.Fatalf("pinned list rendered %q, want %q", got, want)
	}
	unpinned := inventory.EdgeNode{Name: "edge-eu-1"}
	if got, want := edgeManifestNodeFoghornAddr(unpinned, "frameworks.network", "media-eu-1"), "foghorn.media-eu-1.frameworks.network:18029"; got != want {
		t.Fatalf("unpinned node rendered %q, want the cell name %q", got, want)
	}
}

// A manifest's pinned foghorn_addr is there because the cell's public name
// does not resolve on the edge's network, and pre-registration answers with
// that public name, so the pin must win. Without a pin, pre-registration's
// answer wins over the derived cell name and the stored enrollment.
func TestManifestEdgeFoghornAddrPinnedWinsOverPreRegistration(t *testing.T) {
	t.Parallel()
	const (
		pinned   = "192.168.10.20:18029,192.168.10.21:18029"
		preReg   = "foghorn.staging-media-us.staging.frameworks.network:18029"
		cellName = "foghorn.staging-media-us.staging.frameworks.network:18029"
		enrolled = "foghorn.old.staging.frameworks.network:18029"
		context  = "foghorn.context.example:18029"
	)
	cases := []struct {
		name                                string
		pinned, preReg, cell, enrolled, ctx string
		want                                string
	}{
		{"pin beats pre-registration", pinned, preReg, cellName, enrolled, context, pinned},
		{"pre-registration beats cell name", "", "foghorn.regional.example:18029", cellName, enrolled, context, "foghorn.regional.example:18029"},
		{"cell name beats stored enrollment", "", "", cellName, enrolled, context, cellName},
		{"stored enrollment beats context", "", "", "", enrolled, context, enrolled},
		{"context last", "", "", "", "", context, context},
	}
	for _, tc := range cases {
		if got := manifestEdgeFoghornAddr(tc.pinned, tc.preReg, tc.cell, tc.enrolled, tc.ctx); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	node := inventory.EdgeNode{Name: "edge-us-remote", FoghornAddr: " 192.168.10.20:18029, 192.168.10.21:18029 "}
	if got := edgeManifestNodePinnedFoghornAddr(node); got != pinned {
		t.Fatalf("pinned foghorn_addr = %q, want %q", got, pinned)
	}
	if got := edgeManifestNodePinnedFoghornAddr(inventory.EdgeNode{Name: "edge-eu-1"}); got != "" {
		t.Fatalf("unpinned node reported pin %q", got)
	}
}

func TestEdgeFoghornUsesInternalCAChecksEveryEntry(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"foghorn.media-eu-1.frameworks.network:18029":                        false,
		"192.168.10.17:18029,192.168.10.18:18029":                            true,
		"foghorn.media-eu-1.frameworks.network:18029,foghorn.internal:18019": true,
	}
	for addr, want := range cases {
		if got := edgeFoghornUsesInternalCA(addr); got != want {
			t.Errorf("edgeFoghornUsesInternalCA(%q) = %v, want %v", addr, got, want)
		}
	}
}
