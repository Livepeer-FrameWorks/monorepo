package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// meshProbeHost is a host as the probe script sees it: stand-ins for the
// commands the script runs, answering from the fields.
type meshProbeHost struct {
	active     string
	resolved   string
	noGetent   bool
	allowedIPs string
	wgErr      string
	viaWG      []string
}

// runMeshProbe runs the real probe script through sh with only the stand-in
// commands and the text tools it pipes through on PATH.
func runMeshProbe(t *testing.T, host meshProbeHost, readAllowedIPs bool, peerIPs []string) meshHostProbe {
	t.Helper()
	bin := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("systemctl", `echo "$FAKE_ACTIVE"; [ "$FAKE_ACTIVE" = active ]`)
	if !host.noGetent {
		write("getent", `[ -n "$FAKE_RESOLVED" ] || exit 2; echo "$FAKE_RESOLVED quartermaster.internal"`)
	}
	write("id", `echo 0`)
	write("wg", `if [ -n "$FAKE_WG_ERR" ]; then echo "$FAKE_WG_ERR" >&2; exit 1; fi; printf '%s\n' "$FAKE_WG"`)
	write("ip", `for peer in $FAKE_VIA_WG; do if [ "$peer" = "$3" ]; then printf '%s dev wg0 src 10.88.0.1 uid 0 \n    cache\n' "$3"; exit 0; fi; done; printf '%s via 192.0.2.1 dev eth0 src 192.0.2.10 uid 0 \n    cache\n' "$3"`)
	for _, tool := range []string{"awk", "head", "tr"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not available: %v", err)
	}
	cmd := exec.Command(sh, "-c", meshProbeScript(readAllowedIPs, peerIPs))
	cmd.Env = []string{
		"PATH=" + bin,
		"FAKE_ACTIVE=" + host.active,
		"FAKE_RESOLVED=" + host.resolved,
		"FAKE_WG=" + host.allowedIPs,
		"FAKE_WG_ERR=" + host.wgErr,
		"FAKE_VIA_WG=" + strings.Join(host.viaWG, " "),
	}
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe script failed: %v", err)
	}
	return parseMeshProbe(string(stdout))
}

// The gate asks each host everything in one command. Every answer must still
// be read as its own, and each problem named as the per-command gate named it.
func TestMeshProbeReportsEachProblemOfAHost(t *testing.T) {
	expectedPeers := map[string]string{"core-2": "10.88.0.2", "core-3": "10.88.0.3"}
	routedPeers := map[string]string{"core-2": "10.88.0.2", "core-3": "10.88.0.3"}
	peerIPs := []string{"10.88.0.2", "10.88.0.3"}
	healthy := meshProbeHost{
		active:     "active",
		resolved:   "10.88.0.2",
		allowedIPs: "peerkeyA=\t10.88.0.2/32\npeerkeyB=\t10.88.0.3/32",
		viaWG:      peerIPs,
	}
	with := func(change func(*meshProbeHost)) meshProbeHost {
		host := healthy
		change(&host)
		return host
	}
	for _, tc := range []struct {
		name string
		host meshProbeHost
		want []string
	}{
		{name: "healthy", host: healthy},
		{
			name: "privateer stopped",
			host: with(func(h *meshProbeHost) { h.active = "inactive" }),
			want: []string{"core-1: privateer is inactive"},
		},
		{
			name: "resolver does not answer",
			host: with(func(h *meshProbeHost) { h.resolved = "" }),
			want: []string{"core-1: system resolver cannot resolve 'quartermaster.internal'"},
		},
		{
			name: "getent missing",
			host: with(func(h *meshProbeHost) { h.noGetent = true }),
			want: []string{"core-1: 'getent' is not installed - required for mesh DNS verification"},
		},
		{
			name: "peer missing from wg0 and its route off the mesh",
			host: with(func(h *meshProbeHost) {
				h.allowedIPs = "peerkeyA=\t10.88.0.2/32"
				h.viaWG = []string{"10.88.0.2"}
			}),
			want: []string{
				"core-1: expected mesh peer core-3 (10.88.0.3/32) is missing from wg0 allowed-ips",
				"core-1: mesh route to core-3 (10.88.0.3) is not via wg0: 10.88.0.3 via 192.0.2.1 dev eth0 src 192.0.2.10 uid 0      cache",
			},
		},
		{
			name: "wg0 unreadable",
			host: with(func(h *meshProbeHost) { h.wgErr = "Unable to access interface: No such device" }),
			want: []string{"core-1: cannot read wg0 peer allowed-ips: Unable to access interface: No such device"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := runMeshProbe(t, tc.host, true, peerIPs)
			got := meshProbeProblems("core-1", probe, expectedPeers, routedPeers)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("problems = %q\nwant       %q\nprobe = %+v", got, tc.want, probe)
			}
			if len(tc.want) == 0 && probe.Resolved != "10.88.0.2" {
				t.Fatalf("resolved = %q, want the address the resolver answered", probe.Resolved)
			}
		})
	}
}

// A host with no expected peer is not asked for wg0, and a gate over one host
// asks for no route; neither may read as a problem.
func TestMeshProbeAsksOnlyWhatTheGateCompares(t *testing.T) {
	script := meshProbeScript(false, nil)
	if strings.Contains(script, "wg show") || strings.Contains(script, "ip route") {
		t.Fatalf("script asks for wg0 or routes nobody compares:\n%s", script)
	}
	probe := runMeshProbe(t, meshProbeHost{active: "active", resolved: "10.88.0.2"}, false, nil)
	if got := meshProbeProblems("core-1", probe, nil, nil); len(got) != 0 {
		t.Fatalf("problems = %q, want none", got)
	}
}
