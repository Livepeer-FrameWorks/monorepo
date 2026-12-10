package provisioner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	clickhouseRoleDir       = "ansible/collections/ansible_collections/frameworks/infra/roles/clickhouse/"
	clickhouseInstallDebian = clickhouseRoleDir + "tasks/install-debian.yml"
)

// runTaskFile runs one task file on localhost through ansible-playbook with the
// given vars, and returns the JSON of the capture expression after the tasks
// ran. A path under defaults/ is loaded as the play's vars instead. handlers is
// YAML for the play's handlers section, so a task file that notifies role
// handlers can be run without the role.
func runTaskFile(t *testing.T, fileRel string, vars map[string]any, capture, handlers string) (string, string, error) {
	t.Helper()
	requireAnsiblePlaybook(t)
	src, err := filepath.Abs("../../../" + fileRel)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "captured.json")
	play := "- hosts: localhost\n  gather_facts: false\n"
	include := `    - ansible.builtin.include_tasks: "` + src + `"
`
	if strings.Contains(fileRel, "/defaults/") {
		play += `  vars_files: ["` + src + `"]
`
		include = ""
	}
	play += `  tasks:
` + include + `    - ansible.builtin.meta: flush_handlers
    - ansible.builtin.copy:
        content: "{{ (` + capture + `) | to_json }}"
        dest: "` + out + `"
        mode: "0600"
`
	if handlers != "" {
		play += "  handlers:\n" + handlers
	}
	playbook := filepath.Join(dir, "play.yml")
	if err = os.WriteFile(playbook, []byte(play), 0o600); err != nil {
		t.Fatal(err)
	}
	if vars == nil {
		vars = map[string]any{}
	}
	encoded, err := json.Marshal(vars)
	if err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(dir, "vars.json")
	if err = os.WriteFile(varsPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "ansible-playbook", "-i", "localhost,", "-c", "local", playbook, "-e", "@"+varsPath)
	cmd.Env = append(os.Environ(), "ANSIBLE_NOCOLOR=1")
	output, runErr := cmd.CombinedOutput()
	if runErr != nil {
		return "", string(output), runErr
	}
	captured, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(captured), string(output), nil
}

type pinTask struct {
	Name string         `yaml:"name"`
	Raw  map[string]any `yaml:",inline"`
}

func readRoleTasks(t *testing.T, path string) []pinTask {
	t.Helper()
	var tasks []pinTask
	if err := yaml.Unmarshal([]byte(readRepoFile(t, path)), &tasks); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return tasks
}

func taskIndex(tasks []pinTask, match func(pinTask) bool) int {
	return slices.IndexFunc(tasks, match)
}

func includesTaskFile(file string) func(pinTask) bool {
	return func(task pinTask) bool {
		for _, key := range []string{"ansible.builtin.include_tasks", "ansible.builtin.import_tasks"} {
			if task.Raw[key] == file {
				return true
			}
		}
		return false
	}
}

func clickhousePinnedInstall(t *testing.T, tasks []pinTask) (int, map[string]any) {
	t.Helper()
	i := taskIndex(tasks, func(task pinTask) bool { return task.Name == "ClickHouse | install pinned packages" })
	if i < 0 {
		t.Fatal("install-debian.yml has no pinned package install")
	}
	apt, ok := tasks[i].Raw["ansible.builtin.apt"].(map[string]any)
	if !ok {
		t.Fatalf("pinned install is not an ansible.builtin.apt task: %v", tasks[i].Raw)
	}
	return i, apt
}

// apt upgrade moves a package installed at a pinned version unless it is held.
// The ClickHouse role holds what it pins, and lifts the hold only for its own
// install.
func TestClickHouseRoleHoldsItsPinnedPackages(t *testing.T) {
	tasks := readRoleTasks(t, clickhouseInstallDebian)
	install, apt := clickhousePinnedInstall(t, tasks)
	if apt["allow_change_held_packages"] != true {
		t.Fatalf("pinned install must replace its own held packages (allow_change_held_packages: true): %v", apt)
	}
	hold := taskIndex(tasks, func(task pinTask) bool {
		selections, ok := task.Raw["ansible.builtin.dpkg_selections"].(map[string]any)
		return ok && selections["selection"] == "hold" && task.Raw["loop"] == "{{ frameworks_clickhouse_pinned_packages }}"
	})
	if hold < 0 {
		t.Fatal("install-debian.yml does not hold frameworks_clickhouse_pinned_packages")
	}
	if hold < install {
		t.Fatal("the hold must follow the pinned install")
	}

	captured, output, err := runTaskFile(t, clickhouseRoleDir+"defaults/main.yml", nil, "[frameworks_clickhouse_pinned_packages, frameworks_clickhouse_packages]", "")
	if err != nil {
		t.Fatalf("load role defaults: %v\n%s", err, output)
	}
	var got [][]string
	if err := json.Unmarshal([]byte(captured), &got); err != nil {
		t.Fatalf("decode %s: %v", captured, err)
	}
	wantPinned := []string{"clickhouse-client", "clickhouse-common-static", "clickhouse-server"}
	if !slices.Equal(got[0], wantPinned) {
		t.Fatalf("frameworks_clickhouse_pinned_packages = %v, want %v", got[0], wantPinned)
	}
	wantPackages := []string{"procps", "clickhouse-client=24.8.9.95", "clickhouse-common-static=24.8.9.95", "clickhouse-server=24.8.9.95"}
	if !slices.Equal(got[1], wantPackages) {
		t.Fatalf("frameworks_clickhouse_packages = %v, want %v", got[1], wantPackages)
	}
}

// A newer ClickHouse line can write on-disk formats an older line cannot read
// (Keeper snapshot format v8 from 26.4 on), so the role refuses to install an
// older line than the one installed.
func TestClickHouseRoleRefusesOlderReleaseLine(t *testing.T) {
	tasks := readRoleTasks(t, clickhouseInstallDebian)
	install, apt := clickhousePinnedInstall(t, tasks)
	if apt["allow_downgrades"] != "{{ frameworks_clickhouse_allow_downgrade }}" {
		t.Fatalf("pinned install allows downgrades unconditionally: allow_downgrades = %v", apt["allow_downgrades"])
	}
	guard := taskIndex(tasks, includesTaskFile("_version_guard.yml"))
	if guard < 0 || guard > install {
		t.Fatal("install-debian.yml must run _version_guard.yml before the pinned install")
	}

	cases := []struct {
		name      string
		installed []string
		target    string
		refused   bool
		downgrade bool
	}{
		{name: "fresh host", installed: nil, target: "26.8.60.11"},
		{name: "same version", installed: []string{"26.8.60.11", "26.8.60.11"}, target: "26.8.60.11"},
		{name: "upgrade across lines", installed: []string{"26.3.10.62"}, target: "26.8.60.11"},
		{name: "upgrade within the line", installed: []string{"26.8.40.7"}, target: "26.8.60.11"},
		{name: "downgrade within the line", installed: []string{"26.3.17.56", "26.3.10.62"}, target: "26.3.10.62", downgrade: true},
		{name: "downgrade across lines", installed: []string{"26.8.40.7"}, target: "26.3.10.62", refused: true},
		{name: "downgrade across years", installed: []string{"26.3.10.62"}, target: "25.8.12.1", refused: true},
		{name: "one package on a newer line", installed: []string{"26.3.10.62", "26.8.40.7"}, target: "26.3.10.62", refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captured, output, err := runTaskFile(t, clickhouseRoleDir+"tasks/_version_guard.yml", map[string]any{
				"clickhouse_version":                       tc.target,
				"frameworks_clickhouse_installed_versions": tc.installed,
			}, "frameworks_clickhouse_allow_downgrade", "")
			if tc.refused {
				if err == nil {
					t.Fatalf("installing %s over %v was allowed", tc.target, tc.installed)
				}
				for _, want := range append([]string{"Refusing to install ClickHouse " + tc.target}, tc.installed...) {
					if !strings.Contains(output, want) {
						t.Fatalf("refusal does not name %q:\n%s", want, output)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("installing %s over %v was refused: %v\n%s", tc.target, tc.installed, err, output)
			}
			if want := map[bool]string{true: "true", false: "false"}[tc.downgrade]; captured != want {
				t.Fatalf("frameworks_clickhouse_allow_downgrade = %s, want %s", captured, want)
			}
		})
	}
}

// needrestart never restarts ClickHouse, so a package change leaves Keeper and
// the server on the replaced binary until the role restarts them.
func TestClickHouseRoleRestartsServicesOnReplacedBinaries(t *testing.T) {
	tasks := readRoleTasks(t, clickhouseInstallDebian)
	install, _ := clickhousePinnedInstall(t, tasks)
	detect := taskIndex(tasks, includesTaskFile("_replaced_binaries.yml"))
	restart := taskIndex(tasks, includesTaskFile("_restart_replaced_binaries.yml"))
	if detect < install || restart < detect {
		t.Fatalf("install-debian.yml must detect replaced binaries after the pinned install and then restart them (install=%d detect=%d restart=%d)", install, detect, restart)
	}
	validate := readRoleTasks(t, clickhouseRoleDir+"tasks/validate.yml")
	var validateText strings.Builder
	if err := yaml.NewEncoder(&validateText).Encode(validate); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"_replaced_binaries.yml", "frameworks_clickhouse_replaced_units | length == 0", "ch_version.stdout | trim == clickhouse_version"} {
		if !strings.Contains(validateText.String(), want) {
			t.Fatalf("validate.yml does not check %q", want)
		}
	}

	handlers := `    - name: Record Keeper restart
      listen: keeper restart
      ansible.builtin.set_fact:
        restarted: "{{ restarted | default([]) + ['keeper'] }}"
    - name: Record server restart
      listen: clickhouse restart
      ansible.builtin.set_fact:
        restarted: "{{ restarted | default([]) + ['server'] }}"
`
	cases := []struct {
		name     string
		replaced []string
		keeper   bool
		want     []string
	}{
		{name: "nothing replaced", replaced: []string{}, keeper: true, want: []string{}},
		{name: "both replaced", replaced: []string{"clickhouse-keeper", "clickhouse-server"}, keeper: true, want: []string{"keeper", "server"}},
		{name: "server replaced", replaced: []string{"clickhouse-server"}, keeper: true, want: []string{"server"}},
		{name: "keeper replaced", replaced: []string{"clickhouse-keeper"}, keeper: true, want: []string{"keeper"}},
		{name: "singleton", replaced: []string{"clickhouse-server"}, keeper: false, want: []string{"server"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keeperNodes := []map[string]any{}
			if tc.keeper {
				keeperNodes = append(keeperNodes, map[string]any{"id": 1, "host": "127.0.0.1", "port": 9181})
			}
			captured, output, err := runTaskFile(t, clickhouseRoleDir+"tasks/_restart_replaced_binaries.yml", map[string]any{
				"frameworks_clickhouse_replaced_units": tc.replaced,
				"clickhouse_keeper_nodes":              keeperNodes,
			}, "restarted | default([])", handlers)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, output)
			}
			var got []string
			if err := json.Unmarshal([]byte(captured), &got); err != nil {
				t.Fatalf("decode %s: %v", captured, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("restarted %v, want %v (Keeper before the server)", got, tc.want)
			}
		})
	}
}
