package provisioner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/sourcedir"
)

func TestRemoteDevRunPreservesRemoteEnvironmentAndArguments(t *testing.T) {
	packageDir := sourcedir.Package(t)
	root := filepath.Clean(filepath.Join(packageDir, "../../.."))
	bin := t.TempDir()
	// Unpack the remote shell argument without executing it or contacting a host.
	stub := "#!/bin/bash\nfor arg; do last=$arg; done\neval \"set -- $last\"\nprintf '%s' \"$3\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	// submit prints the job id the host returns, which the stub makes the rendered submit script; run would then
	// attach to that job, which needs the host. The host's admission locks are tested by test-remote-dev-job.sh.
	cmd := exec.CommandContext(t.Context(), "bash", "scripts/remote-dev.sh", "submit", "test-slot", "printf", "a b;$HOME")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "REMOTE_DEV_HOST=example.invalid", "REMOTE_DEV_PORT=22", "REMOTE_DEV_USER=tester")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("render remote command: %v: %s", err, out)
	}
	for _, want := range []string{
		`export PATH="$PNPM_HOME/bin:$PNPM_HOME:$HOME/go/bin:$CARGO_HOME/bin:$PATH"`,
		`mkdir -p "$GOCACHE" "$GOMODCACHE" "$PNPM_HOME/bin" "$PNPM_STORE_DIR" "$CARGO_HOME"`,
		`export REMOTE_DEV_JOB_TMP=/srv/frameworks-dev/cache/tester/job-tmp`,
		`exec bash scripts/remote-dev-jobs.sh submit test-slot auto 0 -- printf a\ b\;\$HOME`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("remote command lacks %q: %s", want, out)
		}
	}
}

func TestRemoteDevHelpNeedsNoSecrets(t *testing.T) {
	packageDir := sourcedir.Package(t)
	root := filepath.Clean(filepath.Join(packageDir, "../../.."))
	cmd := exec.CommandContext(t.Context(), "bash", "scripts/remote-dev.sh", "--help")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "FRAMEWORKS_GITOPS_DIR="+t.TempDir(), "REMOTE_DEV_HOST=", "REMOTE_DEV_PORT=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Usage:") {
		t.Fatalf("help requires deployment secrets: %v: %s", err, out)
	}
}
