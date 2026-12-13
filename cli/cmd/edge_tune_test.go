package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/internal/hostbaseline"
	"frameworks/cli/pkg/provisioner"

	"github.com/spf13/cobra"
)

// `edge tune --write` wrote /etc/sysctl.d/frameworks-edge.conf and
// /etc/security/limits.d/frameworks-edge.conf with its own values. That
// sysctl file sorts after 90-frameworks-baseline.conf, so its stale values won
// at boot. The command now has no target paths of its own: it applies the
// edge role's host baseline, which writes the canonical 90/91 files.
func TestEdgeTuneWritesNoFilesOfItsOwn(t *testing.T) {
	t.Parallel()
	cmd := newEdgeTuneCmd()
	for _, flag := range []string{"sysctl-path", "limits-path"} {
		if f := cmd.Flags().Lookup(flag); f != nil {
			t.Errorf("edge tune still writes its own file through --%s (default %s)", flag, f.DefValue)
		}
	}
}

func repoHostBaseline(t *testing.T) hostbaseline.Baseline {
	t.Helper()
	dir, err := filepath.Abs("../../ansible")
	if err != nil {
		t.Fatal(err)
	}
	b, err := hostbaseline.LoadFS(os.DirFS(dir))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type fakeEdgeTune struct {
	euid      int
	probe     string
	applied   bool
	confirmed bool
	refuse    bool
}

func (f *fakeEdgeTune) deps(t *testing.T, goos string) edgeTuneDeps {
	b := repoHostBaseline(t)
	return edgeTuneDeps{
		goos:     goos,
		euid:     func() int { return f.euid },
		baseline: func() (hostbaseline.Baseline, error) { return b, nil },
		plan: func(_ context.Context, keep bool) (provisioner.HostBaselinePlan, error) {
			return provisioner.PlanHostBaseline(func(string) (string, error) { return f.probe, nil }, b, keep)
		},
		apply: func(context.Context, bool) error {
			f.applied = true
			return nil
		},
		confirm: func(provisioner.HostBaselinePlan) error {
			f.confirmed = true
			if f.refuse {
				return errors.New("not confirmed")
			}
			return nil
		},
	}
}

func runEdgeTuneForTest(t *testing.T, f *fakeEdgeTune, goos string, write bool) (string, error) {
	t.Helper()
	cmd := &cobra.Command{}
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	err := runEdgeTune(cmd, write, false, f.deps(t, goos))
	return out.String(), err
}

const staleEdgeProbe = "K net.ipv4.ip_local_port_range\t10000 65535\nK net.core.somaxconn\t8192\nO /etc/sysctl.d/frameworks-edge.conf\nR active\n"

func TestEdgeTunePreviewShowsCanonicalFilesAndChanges(t *testing.T) {
	t.Parallel()
	f := &fakeEdgeTune{euid: 1000, probe: staleEdgeProbe}
	out, err := runEdgeTuneForTest(t, f, "linux", false)
	if err != nil {
		t.Fatal(err)
	}
	if f.applied || f.confirmed {
		t.Fatal("preview applied or asked to apply")
	}
	for _, want := range []string{
		"/etc/sysctl.d/90-frameworks-baseline.conf (create):",
		"/etc/sysctl.d/91-frameworks-edge.conf (create):",
		"/etc/security/limits.d/10-frameworks-baseline.conf (create):",
		"net.ipv4.ip_local_port_range: 10000 65535 -> 32768 60999",
		"net.core.somaxconn: 8192 -> 16384",
		"/etc/sysctl.d/frameworks-edge.conf",
		"Restarted: systemd-resolved",
		"sudo frameworks edge tune --write",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
}

func TestEdgeTuneWriteNeedsRootAndConfirmation(t *testing.T) {
	t.Parallel()
	nonRoot := &fakeEdgeTune{euid: 1000, probe: staleEdgeProbe}
	if _, err := runEdgeTuneForTest(t, nonRoot, "linux", true); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("non-root --write err = %v, want a sudo hint", err)
	}
	if nonRoot.applied {
		t.Fatal("non-root --write applied")
	}

	refused := &fakeEdgeTune{euid: 0, probe: staleEdgeProbe, refuse: true}
	if _, err := runEdgeTuneForTest(t, refused, "linux", true); err == nil {
		t.Fatal("refused confirmation did not stop the apply")
	}
	if refused.applied {
		t.Fatal("applied without confirmation")
	}

	root := &fakeEdgeTune{euid: 0, probe: staleEdgeProbe}
	if _, err := runEdgeTuneForTest(t, root, "linux", true); err != nil {
		t.Fatal(err)
	}
	if !root.confirmed || !root.applied {
		t.Fatalf("root --write: confirmed %v, applied %v", root.confirmed, root.applied)
	}
}

func TestEdgeTuneMacOSUsesNodeTuningValues(t *testing.T) {
	t.Parallel()
	f := &fakeEdgeTune{}
	out, err := runEdgeTuneForTest(t, f, "darwin", false)
	if err != nil {
		t.Fatal(err)
	}
	b := repoHostBaseline(t)
	for _, want := range []string{
		"kern.ipc.maxsockbuf=" + b.MustValue("net.core.rmem_max"),
		"kern.ipc.somaxconn=" + b.MustValue("net.core.somaxconn"),
		"maxfiles " + b.NoFile(),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("macOS guidance lacks %q:\n%s", want, out)
		}
	}
}
