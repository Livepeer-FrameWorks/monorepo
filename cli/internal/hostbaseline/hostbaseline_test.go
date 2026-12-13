package hostbaseline

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func repoAnsible(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// cli/internal/hostbaseline/hostbaseline_test.go -> repo root
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "ansible")
}

func repoBaseline(t *testing.T) Baseline {
	t.Helper()
	b, err := LoadFS(os.DirFS(repoAnsible(t)))
	if err != nil {
		t.Fatalf("LoadFS: %v", err)
	}
	return b
}

func TestLoadReadsNodeTuningDefaults(t *testing.T) {
	t.Parallel()
	b := repoBaseline(t)
	for key, want := range map[string]string{
		"net.ipv4.ip_local_port_range":    "32768 60999",
		"net.core.rmem_max":               "67108864",
		"net.core.somaxconn":              "16384",
		"net.ipv4.tcp_congestion_control": "bbr",
	} {
		if got := b.Value(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := b.NoFile(); got != "1048576" {
		t.Errorf("nofile = %q, want 1048576", got)
	}
}

// TestObsoleteFilesCoverEveryHistoricalHostFile pins every host file an
// earlier release wrote (git log -S over ansible/ and cli/): removing one
// from node_tuning_obsolete_files would leave it on hosts that skipped the
// release which stopped writing it.
func TestObsoleteFilesCoverEveryHistoricalHostFile(t *testing.T) {
	t.Parallel()
	b := repoBaseline(t)
	for _, name := range []string{
		"/etc/sysctl.d/frameworks-edge.conf",
		"/etc/security/limits.d/frameworks-edge.conf",
		"/etc/sysctl.d/10-frameworks-baseline.conf",
		"/etc/sysctl.d/20-frameworks-edge.conf",
		"/etc/sysctl.d/92-frameworks-edge-host-profile.conf",
		"/etc/systemd/system/frameworks-host-profile.path",
		"/etc/systemd/system/frameworks-host-profile.service",
		"/usr/local/libexec/frameworks/frameworks-host-profile",
		"/usr/local/libexec/frameworks/.host-profile-*",
		"/var/lib/frameworks/host-profile",
		"/opt/frameworks/edge/state/host-profile",
		"/var/lib/frameworks/helmsman/host-profile",
	} {
		if !slices.Contains(b.ObsoleteFiles, name) {
			t.Errorf("node_tuning_obsolete_files lacks %s", name)
		}
	}
	for path := range b.PreserveModified {
		if !slices.Contains(b.ObsoleteFiles, path) {
			t.Errorf("node_tuning_obsolete_preserve_modified names %s, which is not an obsolete file", path)
		}
	}
	for _, f := range b.EdgeFiles(false) {
		if slices.Contains(b.ObsoleteFiles, f.Path) {
			t.Errorf("%s is both written and removed as obsolete", f.Path)
		}
	}
}

func TestEdgeFilesRenderTheRoleTemplates(t *testing.T) {
	t.Parallel()
	b := repoBaseline(t)
	files := b.EdgeFiles(false)
	byPath := map[string]string{}
	for _, f := range files {
		byPath[f.Path] = f.Content
	}
	core := byPath[CoreSysctlFile]
	if !strings.HasPrefix(core, "# Managed by frameworks.infra.node_tuning.") {
		t.Errorf("core sysctl file does not start with the template header:\n%s", core)
	}
	if !strings.Contains(core, "\nnet.ipv4.ip_local_port_range = 32768 60999\n") {
		t.Errorf("core sysctl file lacks the source-port range:\n%s", core)
	}
	if strings.Contains(core, "{%") || strings.Contains(core, "{{") {
		t.Errorf("core sysctl file kept template syntax:\n%s", core)
	}
	if !strings.HasSuffix(byPath[EdgeSysctlFile], "net.ipv4.tcp_notsent_lowat = 16384\n") {
		t.Errorf("edge sysctl file does not end with its last sorted key:\n%s", byPath[EdgeSysctlFile])
	}
	if !strings.Contains(byPath[LimitsFile], "*            hard   nofile       1048576\n") {
		t.Errorf("limits file lacks the padded nofile line:\n%q", byPath[LimitsFile])
	}
	if byPath[ResolverFile] != resolverFileContents {
		t.Errorf("resolver drop-in = %q", byPath[ResolverFile])
	}
	if len(b.EdgeFiles(true)) != len(files)-1 {
		t.Errorf("keepLocalDiscovery must leave out only the resolver drop-in")
	}
}

// TestResolverFileMatchesNodeTuning keeps the Go copy of the resolver drop-in
// equal to the content resolved.yml writes.
func TestResolverFileMatchesNodeTuning(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoAnsible(t), roleDir, "tasks/resolved.yml"))
	if err != nil {
		t.Fatal(err)
	}
	indented := ""
	for line := range strings.SplitSeq(strings.TrimSuffix(resolverFileContents, "\n"), "\n") {
		indented += "      " + line + "\n"
	}
	if !strings.Contains(string(data), indented) {
		t.Fatalf("resolved.yml does not write %q", resolverFileContents)
	}
}
