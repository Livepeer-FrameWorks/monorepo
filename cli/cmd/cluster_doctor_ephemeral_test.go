package cmd

import (
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func TestListenersInEphemeralRange(t *testing.T) {
	planned := []plannedListener{
		{Port: 18006, Owner: "decklog"},
		{Port: 26379, Owner: "sentinel"},
		{Port: 51820, Proto: "udp", Owner: "wireguard"},
	}
	ports := func(ls []plannedListener) []int {
		var out []int
		for _, l := range ls {
			out = append(out, l.Port)
		}
		return out
	}
	for name, tc := range map[string]struct {
		probe string
		want  []int
	}{
		// What staging ran when Decklog lost 18006 to a source port.
		"wide range, nothing reserved":       {probe: "10000\t65535\n\n", want: []int{18006, 26379, 51820}},
		"kernel default, nothing reserved":   {probe: "32768\t60999\n\n", want: []int{51820}},
		"kernel default, wireguard reserved": {probe: "32768\t60999\n51820\n", want: nil},
		"wide range, ranges reserved":        {probe: "10000\t65535\n18000-19999,26379,51820\n", want: nil},
	} {
		low, high, reserved, err := parseEphemeralPorts(tc.probe)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := ports(listenersInEphemeralRange(low, high, reserved, planned)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: exposed ports %v, want %v", name, got, tc.want)
		}
	}
}

func TestHostFixedListenersIncludeWireGuard(t *testing.T) {
	manifest := &inventory.Manifest{Hosts: map[string]inventory.Host{"mesh": {Name: "mesh", WireguardIP: "10.0.0.1"}}}
	got := hostFixedListeners(manifest, map[string]map[int]string{"mesh": {18006: "decklog"}}, "mesh")
	var wg bool
	for _, l := range got {
		if l.Port == 51820 && l.Proto == "udp" {
			wg = true
		}
	}
	if !wg || len(got) != 2 {
		t.Fatalf("fixed listeners %+v, want decklog and the WireGuard port", got)
	}
}

// A Linux container edge uses host networking, so its listeners share the
// host's source-port range: the doctor checks it like a native edge.
func TestDoctorEphemeralRangeChecksCoverContainerEdges(t *testing.T) {
	manifest := &inventory.Manifest{Hosts: map[string]inventory.Host{"core-1": {}}}
	checks := doctorEphemeralRangeChecks(nil, manifest, []diagnoseHost{
		{Name: "core-1"},
		{Name: "edge-native", Edge: true, EdgeMode: "native"},
		{Name: "edge-container", Edge: true, EdgeMode: "container"},
	})
	var names []string
	for _, c := range checks {
		names = append(names, c.name)
	}
	want := []string{"Source-port range on core-1", "Source-port range on edge-native (edge)", "Source-port range on edge-container (edge)"}
	if !slices.Equal(names, want) {
		t.Fatalf("checks = %v, want %v", names, want)
	}
}

// A failing source-port range or listener check points at the flow that
// converges the host baseline, not at `cluster logs "<check label>"`.
func TestHostBaselineChecksRemediateThroughProvision(t *testing.T) {
	for label, want := range map[string]string{
		"Source-port range on edge-eu-1 (edge)": "frameworks edge provision --manifest",
		"Listeners on edge-eu-1 (edge)":         "frameworks edge provision --manifest",
		"Source-port range on core-eu-1":        "frameworks cluster provision",
		"Listeners on core-eu-1":                "frameworks cluster provision",
	} {
		step := doctorServiceRemediation(label)
		if !strings.HasPrefix(step.Cmd, want) {
			t.Errorf("%q: remediation %q, want %q", label, step.Cmd, want)
		}
		if strings.HasSuffix(label, "(edge)") && !strings.Contains(step.Why, "sudo frameworks edge tune --write") {
			t.Errorf("%q: remediation does not name the self-hosted fix: %q", label, step.Why)
		}
	}
}
