package provisioner

import (
	"regexp"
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
		{roles + "edge/tasks/install-native-linux-caddy.yml", "edge", "install-native-linux-caddy-files.yml"},
		{roles + "edge/tasks/install-native-darwin-caddy.yml", "edge", "install-native-darwin-caddy-files.yml"},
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

	assertSharedLockScript(t, roles)
}

// The edge role installs Caddy only when the pinned marker is the only one,
// and removes every marker before the first file changes, the rule the
// mistserver role uses. A marker that an older Helmsman left beside the pinned
// one means the files can be another build's.
func TestEdgeCaddyReinstallsUnlessOnlyThePinnedMarkerIsLeft(t *testing.T) {
	const roles = "ansible/collections/ansible_collections/frameworks/infra/roles/"
	for _, tc := range []struct{ file, suffix string }{
		{roles + "edge/tasks/install-native-linux-caddy-files.yml", ""},
		{roles + "edge/tasks/install-native-darwin-caddy-files.yml", " (darwin)"},
	} {
		decide, _ := moduleSpec(roleTaskByName(t, tc.file, "Determine whether Caddy reinstall is required"+tc.suffix), "set_fact")
		rule := stringValue(decide["edge_caddy_reinstall_required"])
		for _, want := range []string{"edge_caddy_binary_stat.stat.exists", "edge_caddy_sentinels.files", "!= [edge_caddy_install_sentinel | basename]"} {
			if !strings.Contains(rule, want) {
				t.Errorf("%s: the reinstall rule must use %q: %s", tc.file, want, rule)
			}
		}
		var tasks []any
		if err := yaml.Unmarshal([]byte(readRepoFile(t, tc.file)), &tasks); err != nil {
			t.Fatalf("parse %s: %v", tc.file, err)
		}
		// The markers are read and the decision made before any marker goes,
		// so a stray marker always leads to the reinstall that removes it.
		order := []string{}
		walkRoleBlocks(tasks, nil, func(task map[string]any, enclosing []map[string]any) {
			name := stringValue(task["name"])
			if name == "Find Caddy install sentinels"+tc.suffix || name == "Determine whether Caddy reinstall is required"+tc.suffix {
				order = append(order, name)
				return
			}
			if name != "Remove Caddy install sentinels before reinstall"+tc.suffix && name != "Extract Caddy"+tc.suffix {
				return
			}
			gated := false
			for _, block := range enclosing {
				conds, _ := block["when"].([]any)
				gated = gated || slices.Contains(conds, any("edge_caddy_reinstall_required | bool"))
			}
			if !gated {
				t.Errorf("%s: %q must run only when a reinstall is required", tc.file, name)
			}
			order = append(order, name)
		})
		if !slices.Equal(order, []string{
			"Find Caddy install sentinels" + tc.suffix, "Determine whether Caddy reinstall is required" + tc.suffix,
			"Remove Caddy install sentinels before reinstall" + tc.suffix, "Extract Caddy" + tc.suffix,
		}) {
			t.Errorf("%s: the markers must be read and the reinstall decided before every marker is removed, and that before the extract: %v", tc.file, order)
		}
	}
}

// The edge role imports its Linux and its Darwin tasks, so on either system
// the other system's tasks are skipped and replace every variable registered
// under the same name with a skipped result. The role's Molecule checks must
// not read such a variable: they read the files instead.
func TestEdgeMoleculeChecksReadNoVariableBothSystemsRegister(t *testing.T) {
	const role = "ansible/collections/ansible_collections/frameworks/infra/roles/edge/"
	registered := func(files ...string) map[string]bool {
		out := map[string]bool{}
		for _, file := range files {
			var tasks []any
			if err := yaml.Unmarshal([]byte(readRepoFile(t, role+"tasks/"+file)), &tasks); err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			walkRoleBlocks(tasks, nil, func(task map[string]any, _ []map[string]any) {
				if name := stringValue(task["register"]); name != "" {
					out[name] = true
				}
			})
		}
		return out
	}
	linux := registered("install-native-linux-caddy.yml", "install-native-linux-caddy-files.yml")
	darwin := registered("install-native-darwin-caddy.yml", "install-native-darwin-caddy-files.yml")
	verify := readRepoFile(t, role+"molecule/default/verify.yml")
	for name := range linux {
		if darwin[name] && regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).MatchString(verify) {
			t.Errorf("molecule/default/verify.yml reads %s, which the skipped Darwin tasks replace after the Linux tasks set it", name)
		}
	}
}

func assertSharedLockScript(t *testing.T, roles string) {
	t.Helper()
	for _, role := range []string{"helmsman", "edge"} {
		defaults := readRepoFile(t, roles+role+"/defaults/main.yml")
		if !strings.Contains(defaults, "/../mistserver/files/install-lock.py") {
			t.Errorf("the %s role must run the mistserver role's lock script, so every role takes the lock the same way", role)
		}
	}
	script := readRepoFile(t, roles+"mistserver/files/install-lock.py")
	for _, want := range []string{`LOCK_FILE = ".install.lock"`, "fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)"} {
		if !strings.Contains(script, want) {
			t.Errorf("install-lock.py must take flock(2) on .install.lock like Helmsman (%q missing)", want)
		}
	}
}
