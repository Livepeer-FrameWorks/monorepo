package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/proto"
)

func sandboxedHostFacts() *foghorncontrolpb.NodeHostFacts {
	return &foghorncontrolpb.NodeHostFacts{
		KernelVersion: "6.12.1", LandlockAbi: 6, MptcpEnabled: proto.Bool(false), ShmSizeBytes: 1 << 30,
		MistNoNewPrivileges: proto.Bool(true), MistEnvironmentRead: true,
		MistSandboxEnv:                map[string]string{"MIST_ALLOWED_COMMANDS": "ffmpeg", "MIST_CONFIGURED_READ_PATHS": "/srv/demo"},
		FfmpegPath:                    "/usr/bin/ffmpeg",
		MistInstalledControllerSha256: "aa", MistRunningControllerSha256: "aa", HasEdgeDomain: proto.Bool(true),
	}
}

// diagnose node prints the reported host facts, and an older Helmsman that
// reports none is shown as such instead of as an empty or failing host.
func TestNodeDiagnosisPrintsHostFacts(t *testing.T) {
	for name, tc := range map[string]struct {
		facts *foghorncontrolpb.NodeHostFacts
		want  []string
	}{
		"reported":     {sandboxedHostFacts(), []string{"kernel=6.12.1", "landlock_abi=6", "mptcp=off", "shm=1.0 GiB", "mist_no_new_privileges=yes", "MIST_ALLOWED_COMMANDS=ffmpeg", "MIST_CONFIGURED_READ_PATHS=/srv/demo", "ffmpeg=/usr/bin/ffmpeg", "mist_controller=matches installed package", "edge_domain=yes"}},
		"old helmsman": {nil, []string{"Host facts: not reported"}},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			health := func(context.Context, string, string) (*foghorncontrolpb.GetNodeHealthResponse, error) {
				return &foghorncontrolpb.GetNodeHealthResponse{NodeId: "edge-one", HostFacts: tc.facts}, nil
			}
			if err := runNodeDiagnose(t.Context(), &out, fakeNodeInventory{}, health, perCellFoghornManifest(), "operator-jwt", "edge-one", "", false); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q in:\n%s", want, out.String())
				}
			}
		})
	}
}

// cluster doctor warns on the host facts that weaken an edge: no Landlock, a
// controller without no-new-privileges, no edge domain (peer relay falls back
// to plain HTTP), and a controller that does not run the installed package.
func TestEdgeHostFactsDoctorWarnings(t *testing.T) {
	nodes := []*quartermasterpb.InfrastructureNode{{NodeId: "good"}, {NodeId: "weak"}, {NodeId: "old"}}
	weak := sandboxedHostFacts()
	weak.LandlockAbi = 0
	weak.MistNoNewPrivileges = proto.Bool(false)
	weak.HasEdgeDomain = proto.Bool(false)
	weak.MistRunningControllerSha256 = "bb"
	result := evaluateEdgeHostFacts(nodes, map[string]*foghorncontrolpb.GetNodeHealthResponse{
		"good": {HostFacts: sandboxedHostFacts()}, "weak": {HostFacts: weak}, "old": {},
	})
	if result.OK || result.Status != yugabyteLayoutWarning {
		t.Fatalf("doctor passed a weak edge: %+v", result)
	}
	for _, want := range []string{"weak: no Landlock", "weak: Mist controller runs without no-new-privileges", "weak: no edge domain", "weak: Mist controller does not run the installed package", "old: host facts not reported"} {
		if !strings.Contains(result.Message, want) {
			t.Fatalf("missing %q in %q", want, result.Message)
		}
	}
	if strings.Contains(result.Message, "good:") {
		t.Fatalf("warned about a sound edge: %q", result.Message)
	}
	if ok := evaluateEdgeHostFacts(nodes[:1], map[string]*foghorncontrolpb.GetNodeHealthResponse{"good": {HostFacts: sandboxedHostFacts()}}); !ok.OK {
		t.Fatalf("sound edge failed: %+v", ok)
	}
}

// Landlock restricts the network from ABI 4 (Linux 6.7). With the network off,
// MistUtilSandbox refuses to start a configured command on an older Landlock,
// so doctor names the edges whose sources and configured processes cannot run.
func TestEdgeHostFactsDoctorWarnsOnLandlockWithoutNetworkRules(t *testing.T) {
	facts := func(abi int32, env map[string]string) *foghorncontrolpb.NodeHostFacts {
		f := sandboxedHostFacts()
		f.LandlockAbi = abi
		f.MistSandboxEnv = env
		return f
	}
	off := map[string]string{"MIST_CONFIGURED_READ_PATHS": "/usr", "MIST_CONFIGURED_NET": "none"}
	for name, tc := range map[string]struct {
		facts *foghorncontrolpb.NodeHostFacts
		warn  bool
	}{
		"abi 3, network off":   {facts(3, off), true},
		"abi 1, network unset": {facts(1, map[string]string{"MIST_CONFIGURED_READ_PATHS": "/usr"}), true},
		"abi 3, network any":   {facts(3, map[string]string{"MIST_CONFIGURED_READ_PATHS": "/usr", "MIST_CONFIGURED_NET": "any"}), false},
		"abi 4, network off":   {facts(4, off), false},
		"abi 0, network off":   {facts(0, off), false},
		"abi 3, no sandbox":    {facts(3, map[string]string{"MIST_ALLOWED_COMMANDS": "ffmpeg"}), false},
	} {
		t.Run(name, func(t *testing.T) {
			warnings := strings.Join(hostFactsWarnings("edge", tc.facts), "\n")
			if got := strings.Contains(warnings, "cannot keep configured commands off the network"); got != tc.warn {
				t.Fatalf("warned=%v, want %v: %q", got, tc.warn, warnings)
			}
		})
	}
}
