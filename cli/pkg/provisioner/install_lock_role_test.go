package provisioner

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The mistserver and helmsman roles hold the install lock that Helmsman and
// the edge container's seed hold: the lock is taken before the tasks that
// read the install markers and change files, and released in always, so a
// failed install releases it too.
func TestComponentInstallsHoldTheInstallLock(t *testing.T) {
	const roles = "ansible/collections/ansible_collections/frameworks/infra/roles/"
	for _, tc := range []struct{ file, prefix, imported string }{
		{roles + "mistserver/tasks/install-linux.yml", "mistserver", "install-linux-files.yml"},
		{roles + "mistserver/tasks/install-darwin.yml", "mistserver", "install-darwin-files.yml"},
		{roles + "helmsman/tasks/install-linux.yml", "helmsman", "install-linux-files.yml"},
		{roles + "helmsman/tasks/install-darwin.yml", "helmsman", "install-darwin-files.yml"},
	} {
		var tasks []any
		if err := yaml.Unmarshal([]byte(readRepoFile(t, tc.file)), &tasks); err != nil {
			t.Fatalf("parse %s: %v", tc.file, err)
		}
		take, block := -1, -1
		for i, item := range tasks {
			task, _ := item.(map[string]any)
			if spec, ok := moduleSpec(task, "command"); ok && strings.Contains(stringValue(spec["argv"]), tc.prefix+"_install_lock_argv") &&
				strings.Contains(stringValue(spec["argv"]), "'take'") {
				take = i
			}
			if _, ok := task["block"]; ok && strings.Contains(stringValue(task["name"]), "under the install lock") {
				block = i
				body, _ := task["block"].([]any)
				imports := []string{}
				for _, child := range body {
					if child, ok := child.(map[string]any); ok {
						imports = append(imports, stringValue(child["ansible.builtin.import_tasks"]))
					}
				}
				if !slices.Equal(imports, []string{tc.imported}) {
					t.Errorf("%s: the locked block must import only %s: %v", tc.file, tc.imported, imports)
				}
				always, _ := task["always"].([]any)
				released := false
				for _, child := range always {
					child, _ := child.(map[string]any)
					if spec, ok := moduleSpec(child, "command"); ok && strings.Contains(stringValue(spec["argv"]), "'release'") {
						released = true
					}
				}
				if !released {
					t.Errorf("%s: the locked block must release the lock in always", tc.file)
				}
			}
		}
		if take < 0 || block != take+1 {
			t.Errorf("%s: the lock must be taken right before the locked block (take at %d, block at %d)", tc.file, take, block)
		}
		files := readRepoFile(t, roles+tc.prefix+"/tasks/"+tc.imported)
		for _, want := range []string{".installed-*", "unarchive"} {
			if !strings.Contains(files, want) {
				t.Errorf("%s must hold the marker reads and the extract (%q missing)", tc.imported, want)
			}
		}
	}

	defaults := readRepoFile(t, roles+"helmsman/defaults/main.yml")
	if !strings.Contains(defaults, "/../mistserver/files/install-lock.py") {
		t.Error("the helmsman role must run the mistserver role's lock script, so both take the lock the same way")
	}
	script := readRepoFile(t, roles+"mistserver/files/install-lock.py")
	for _, want := range []string{`LOCK_FILE = ".install.lock"`, "fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)"} {
		if !strings.Contains(script, want) {
			t.Errorf("install-lock.py must take flock(2) on .install.lock like Helmsman (%q missing)", want)
		}
	}
}
