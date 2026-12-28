package provisioner

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

// composeStackFilesApplyTasks are the role's tasks that decide, run and record
// an apply, without the steps that render files as root.
func composeStackFilesApplyTasks(t *testing.T) []map[string]any {
	t.Helper()
	return composeStackInstallTasks(t,
		"Read the stack files digest the containers were created with",
		"Apply compose stack",
		"Record the stack files digest the containers were created with")
}

// A container reads its stack files (a signer's config, a keystore password, a
// Caddyfile) at start, and one that bind-mounts a single file keeps the inode
// it started with after the role replaced the file. Compose sees neither, so
// the role recreates the containers whenever a stack file changed since their
// last successful apply, and only then.
func TestComposeStackRecreatesWhenStackFilesChange(t *testing.T) {
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	projectDir := filepath.Join(t.TempDir(), "stack")
	writeComposeProject(t, projectDir)
	apply := func(t *testing.T, files, secretFiles map[string]string, answers map[string]string) (calls string, changed, failed bool) {
		t.Helper()
		docker := map[string]string{"rows": "/made-up-web|running|none|0|false|0|web\n"}
		for name, content := range answers {
			docker[name] = content
		}
		bin := writeFakeDocker(t, docker)
		vars := composeStackVars(projectDir)
		vars["compose_stack_files"] = files
		vars["compose_stack_secret_files"] = secretFiles
		output, failed := runComposeStackTasks(t, composeStackFilesApplyTasks(t), vars, bin)
		assertNoPrivateOutput(t, output)
		return fakeDockerCalls(t, bin), playChanged(output), failed
	}
	const recreate = " --force-recreate "
	secret := func(price string) map[string]string {
		return map[string]string{"secrets/signer.toml": encode("MaxPricePerHour = " + price + "\n")}
	}
	caddy := map[string]string{"Caddyfile": encode("example.test {\n}\n")}

	steps := []struct {
		name        string
		files       map[string]string
		secretFiles map[string]string
		answers     map[string]string
		wantRecreate,
		wantChanged,
		wantFailed bool
	}{
		{name: "first apply with stack files", files: caddy, secretFiles: secret("1"), wantRecreate: true, wantChanged: true},
		{name: "unchanged stack files", files: caddy, secretFiles: secret("1")},
		{name: "changed secret file", files: caddy, secretFiles: secret("2"), wantRecreate: true, wantChanged: true},
		{name: "unchanged after the recreate", files: caddy, secretFiles: secret("2")},
		{name: "failed apply of a changed secret file", files: caddy, secretFiles: secret("3"),
			answers: map[string]string{"up-status": "14"}, wantRecreate: true, wantFailed: true},
		{name: "retry after the failed apply", files: caddy, secretFiles: secret("3"), wantRecreate: true, wantChanged: true},
		{name: "changed plain stack file", files: map[string]string{"Caddyfile": encode("other.test {\n}\n")}, secretFiles: secret("3"),
			wantRecreate: true, wantChanged: true},
		{name: "no stack files", files: map[string]string{}, secretFiles: map[string]string{}},
	}
	for _, step := range steps {
		calls, changed, failed := apply(t, step.files, step.secretFiles, step.answers)
		if !strings.Contains(calls, " up ") {
			t.Fatalf("%s: docker compose up never ran; calls:\n%s", step.name, calls)
		}
		if strings.Contains(calls, recreate) != step.wantRecreate {
			t.Errorf("%s: up recreates = %v, want %v; calls:\n%s", step.name, strings.Contains(calls, recreate), step.wantRecreate, calls)
		}
		if changed != step.wantChanged || failed != step.wantFailed {
			t.Errorf("%s: changed = %v, failed = %v, want %v and %v", step.name, changed, failed, step.wantChanged, step.wantFailed)
		}
	}
}
