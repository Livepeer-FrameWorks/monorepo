package templates

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"frameworks/cli/internal/hostbaseline"
)

// hostBaselineSetting matches a baseline key set to a value in compose YAML
// (`key: value`), sysctl -w (`key=value`), sysctl.d (`key = value`) and Go
// string syntax, optionally quoted. The macOS edge tune names map to the
// Linux keys whose value they carry.
var hostBaselineSetting = regexp.MustCompile(`((?:net|fs|kernel|vm|kern)\.[a-z0-9_.]+)"?\s*[:=]\s*"?([0-9A-Za-z]+(?:[ \t]+[0-9]+)?)`)

var macOSBaselineKeys = map[string]string{
	"kern.ipc.somaxconn":  "net.core.somaxconn",
	"kern.ipc.maxsockbuf": "net.core.rmem_max",
}

// TestHostBaselineWritersMatchNodeTuning asserts every writer of a host
// baseline value writes node_tuning's value: node_tuning's defaults are the
// only source, and a writer that keeps its own copy falls behind it (`edge
// tune` wrote rmem/wmem_max 16777216 and somaxconn 8192 while node_tuning
// had 67108864 and 16384). Writers that render from the defaults hold no
// literal values; the edge role's compose template must read them from
// node_tuning instead.
func TestHostBaselineWritersMatchNodeTuning(t *testing.T) {
	t.Parallel()

	baseline, err := hostbaseline.LoadFS(os.DirFS(repositoryPath(t, "ansible")))
	if err != nil {
		t.Fatalf("load host baseline: %v", err)
	}
	want := baseline.EdgeSysctls()

	tmpDir := t.TempDir()
	vars := EdgeVars{
		NodeID:          "baseline-node",
		EdgeDomain:      "edge.baseline.test",
		SiteAddress:     "edge.baseline.test",
		AcmeEmail:       "ops@baseline.test",
		FoghornGRPCAddr: "foghorn.baseline.test:18008",
		EnrollmentToken: "baseline-token",
		Mode:            "container",
		EdgeOS:          "darwin",
	}
	if err := WriteEdgeTemplates(tmpDir, vars, true); err != nil {
		t.Fatalf("WriteEdgeTemplates: %v", err)
	}
	rendered := readFile(t, filepath.Join(tmpDir, "docker-compose.edge.yml"))

	writers := map[string]string{
		"rendered macOS docker-compose.edge.yml": rendered,
		"edge role compose.yml.j2":               readFile(t, ansibleTemplatePath(t, "compose.yml.j2")),
		"cli edge tune (cli/cmd/edge.go)":        readFile(t, repositoryPath(t, "cli/cmd/edge.go")),
	}
	for name, content := range writers {
		for _, m := range hostBaselineSetting.FindAllStringSubmatch(content, -1) {
			key, value := m[1], strings.Join(strings.Fields(m[2]), " ")
			if mapped, ok := macOSBaselineKeys[key]; ok {
				key = mapped
			}
			expected, ok := want[key]
			if !ok {
				continue
			}
			if value != expected {
				t.Errorf("%s: %s = %s, node_tuning has %s", name, m[1], value, expected)
			}
		}
	}

	for _, key := range []string{"net.core.somaxconn", "net.ipv4.ip_local_port_range", "net.core.rmem_max", "net.core.wmem_max"} {
		if !strings.Contains(rendered, key) {
			t.Errorf("rendered macOS compose file does not set %s", key)
		}
	}
	if !strings.Contains(writers["edge role compose.yml.j2"], "edge_host_baseline_sysctls[") {
		t.Errorf("edge role compose.yml.j2 does not read its sysctl values from node_tuning (edge_host_baseline_sysctls)")
	}
}
