package provisioner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Helmsman's updater must leave this same file for the same package
// (api_sidecar/internal/updater), so a run after an update changes nothing.
func TestMistserverRoleWritesTheManifestHelmsmanLeaves(t *testing.T) {
	requireAnsiblePlaybook(t)
	const roleDir = "ansible/collections/ansible_collections/frameworks/infra/roles/mistserver/tasks/"
	want := readRepoFile(t, "api_sidecar/internal/updater/testdata/mist-manifest.golden")
	for file, dirVar := range map[string]string{
		"install-linux-files.yml":  "mistserver_install_dir",
		"install-darwin-files.yml": "mistserver_darwin_base_dir",
	} {
		t.Run(file, func(t *testing.T) {
			tasks := readRoleTasks(t, roleDir+file)
			i := taskIndex(tasks, func(task pinTask) bool { return task.Name == "Write MistServer artifact manifest" })
			if i < 0 {
				t.Fatalf("%s writes no manifest", file)
			}
			module, ok := tasks[i].Raw["ansible.builtin.copy"].(map[string]any)
			if !ok {
				t.Fatalf("manifest task is not a copy: %v", tasks[i].Raw)
			}
			dir := t.TempDir()
			install := filepath.Join(dir, "mistserver")
			if err := os.MkdirAll(install, 0o755); err != nil {
				t.Fatal(err)
			}
			delete(module, "owner")
			delete(module, "group")
			play, err := yaml.Marshal([]map[string]any{{
				"hosts": "localhost", "gather_facts": false,
				"tasks": []map[string]any{{"ansible.builtin.copy": module}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			playbook := filepath.Join(dir, "play.yml")
			if err = os.WriteFile(playbook, play, 0o600); err != nil {
				t.Fatal(err)
			}
			var manifest map[string]string
			if err = json.Unmarshal([]byte(want), &manifest); err != nil {
				t.Fatal(err)
			}
			vars := map[string]string{
				"mistserver_manifest_file":           filepath.Join(install, "manifest.json"),
				"mistserver_version":                 manifest["version"],
				"mistserver_onnx_profile":            manifest["onnx_profile"],
				"mistserver_artifact_url":            manifest["artifact_url"],
				"mistserver_artifact_checksum":       manifest["artifact_checksum"],
				"mistserver_debug_artifact_url":      manifest["debug_artifact_url"],
				"mistserver_debug_artifact_checksum": manifest["debug_artifact_checksum"],
			}
			vars[dirVar] = install
			if dirVar == "mistserver_darwin_base_dir" {
				vars[dirVar] = dir
			}
			encoded, err := json.Marshal(vars)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "ansible-playbook", "-i", "localhost,", "-c", "local", playbook, "-e", string(encoded))
			cmd.Env = append(os.Environ(), "ANSIBLE_NOCOLOR=1")
			if output, runErr := cmd.CombinedOutput(); runErr != nil {
				t.Fatalf("%v\n%s", runErr, output)
			}
			got, err := os.ReadFile(filepath.Join(install, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			if wantHere := strings.ReplaceAll(want, "/opt/frameworks/mistserver", install); string(got) != wantHere {
				t.Fatalf("the role writes:\n%s\nHelmsman leaves:\n%s", got, wantHere)
			}
		})
	}
}
