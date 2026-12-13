package provisioner

import (
	"encoding/base64"
	"os"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/internal/hostbaseline"
)

func TestClassifyEdgeChangesHostBaselineOnly(t *testing.T) {
	only := ClassifyEdgeChanges([]string{
		"Node_tuning | remove obsolete host files",
		"Node_tuning | write core sysctl baseline",
		"Report host baseline runtime drift",
		"Node_tuning | restart active resolver",
	})
	if !only.HostBaselineOnly || only.Interrupting {
		t.Fatalf("baseline-only drift = %+v, want host baseline only and not interrupting", only)
	}
	if !strings.Contains(only.Summary(), "applies without interrupting media") {
		t.Fatalf("summary %q does not say it applies without interrupting media", only.Summary())
	}
	mixed := ClassifyEdgeChanges([]string{"Report host baseline runtime drift", "Render edge env file"})
	if mixed.HostBaselineOnly {
		t.Fatalf("mixed drift = %+v, want not host baseline only", mixed)
	}
}

func TestHostBaselinePlanParsesProbe(t *testing.T) {
	b, err := hostbaseline.LoadFS(os.DirFS(repoAnsibleDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	files := b.EdgeFiles(false)
	edited := base64.StdEncoding.EncodeToString([]byte("net.core.rmem_max = 1\n"))
	out := strings.Join([]string{
		"K net.ipv4.ip_local_port_range\t10000 65535",
		"K net.core.somaxconn\t16384",
		"K net.core.rmem_max\t16777216",
		"O /etc/sysctl.d/frameworks-edge.conf",
		"O /etc/sysctl.d/92-frameworks-edge-host-profile.conf",
		"C /etc/sysctl.d/frameworks-edge.conf\t" + edited,
		"X /etc/sysctl.d/99-local.conf\tnet.core.rmem_max",
		"X /etc/sysctl.d/99-local.conf\tkernel.unrelated",
		"R active",
	}, "\n")
	plan := parseHostBaselineProbe(b, files, out)
	if !plan.Changes() {
		t.Fatal("plan reports no change")
	}
	want := []HostBaselineKeyChange{{Key: "net.ipv4.ip_local_port_range", Current: "10000 65535", Want: "32768 60999"}}
	if !slices.Equal(plan.KeyChanges, want) {
		t.Errorf("key changes = %+v, want %+v (an overridden key is not set)", plan.KeyChanges, want)
	}
	if len(plan.Obsolete) != 2 {
		t.Errorf("obsolete = %v", plan.Obsolete)
	}
	if len(plan.Backups) != 1 || plan.Backups[0].Content != "net.core.rmem_max = 1\n" {
		t.Errorf("backups = %+v, want the edited frameworks-edge.conf", plan.Backups)
	}
	if len(plan.Overrides) != 1 || !slices.Equal(plan.Overrides[0].Keys, []string{"net.core.rmem_max"}) {
		t.Errorf("overrides = %+v", plan.Overrides)
	}
	if !slices.Equal(plan.Restarts, []string{"systemd-resolved"}) {
		t.Errorf("restarts = %v, want systemd-resolved (its drop-in is created)", plan.Restarts)
	}
	var rendered strings.Builder
	plan.Render(&rendered)
	for _, want := range []string{
		"net.ipv4.ip_local_port_range: 10000 65535 -> 32768 60999",
		"/etc/sysctl.d/90-frameworks-baseline.conf (create):",
		"    | net.ipv4.ip_local_port_range = 32768 60999",
		"/etc/sysctl.d/frameworks-edge.conf was edited; it is kept as /etc/sysctl.d/frameworks-edge.conf.frameworks-bak",
		"Restarted: systemd-resolved",
		"99-local.conf sorts after the baseline and sets net.core.rmem_max",
	} {
		if !strings.Contains(rendered.String(), want) {
			t.Errorf("rendered plan lacks %q:\n%s", want, rendered.String())
		}
	}

	pristine := base64.StdEncoding.EncodeToString([]byte("# Frameworks Edge recommended network tuning\nnet.core.rmem_max = 16777216\nnet.core.wmem_max = 16777216\nnet.core.somaxconn = 8192\nnet.ipv4.ip_local_port_range = 32768 60999\n"))
	noResolver := parseHostBaselineProbe(b, files, "C /etc/sysctl.d/frameworks-edge.conf\t"+pristine+"\nR absent\n")
	if len(noResolver.Backups) != 0 {
		t.Errorf("a file `edge tune` wrote unchanged is backed up: %+v", noResolver.Backups)
	}
	if len(noResolver.Restarts) != 0 || !noResolver.NoResolver {
		t.Errorf("no systemd-resolved: restarts %v, NoResolver %v", noResolver.Restarts, noResolver.NoResolver)
	}
	for _, f := range noResolver.Files {
		if f.Path == hostbaseline.ResolverFile {
			t.Errorf("resolver drop-in planned on a host without systemd-resolved")
		}
	}
}
