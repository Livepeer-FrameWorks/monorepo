package provisioner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A natively installed service reads its rendered files (a signer's config,
// a keystore and its password) at start, so the go_service role restarts it
// when one of them changed, and only then. The role's real task and handlers
// run under --check, which notifies the handler without touching systemd.
func TestGoServiceRestartsWhenServiceFilesChange(t *testing.T) {
	requireAnsiblePlaybook(t)
	requirePinnedCollections(t, repoAnsibleDir(t))
	roleSource := ansibleTreePath(t, "collections", "ansible_collections", "frameworks", "infra", "roles", "go_service")
	raw, err := os.ReadFile(filepath.Join(roleSource, "tasks", "install.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var install []map[string]any
	if err = yaml.Unmarshal(raw, &install); err != nil {
		t.Fatal(err)
	}
	render := slices.IndexFunc(install, func(task map[string]any) bool { return task["name"] == "Render service files" })
	if render < 0 {
		t.Fatal("go_service install.yml has no Render service files task")
	}
	for _, tc := range []struct {
		name        string
		onDisk      string
		wantRestart bool
	}{
		{"changed file", "MaxPricePerHour = 1\n", true},
		{"new file", "", true},
		{"unchanged file", "MaxPricePerHour = 2\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			role := filepath.Join(dir, "roles", "go_service")
			if err := os.MkdirAll(filepath.Join(role, "tasks"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"handlers", "vars"} {
				if err := os.Symlink(filepath.Join(roleSource, kind), filepath.Join(role, kind)); err != nil {
					t.Fatal(err)
				}
			}
			tasks, err := yaml.Marshal(install[render : render+1])
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(role, "tasks", "main.yml"), tasks, 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "signer.toml")
			if tc.onDisk != "" {
				if err = os.WriteFile(path, []byte(tc.onDisk), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			output, failed := runPlayWithFlags(t, dir, "go_service", map[string]any{
				"go_service_name":  "made-up-signer",
				"go_service_files": []map[string]string{{"path": path, "content": "MaxPricePerHour = 2\n"}},
			}, "", "--check")
			if failed {
				t.Fatalf("the play failed:\n%s", output)
			}
			if restarted := strings.Contains(output, "RUNNING HANDLER [go_service : Restart go_service]"); restarted != tc.wantRestart {
				t.Errorf("restart handler ran = %v, want %v:\n%s", restarted, tc.wantRestart, output)
			}
		})
	}
}
