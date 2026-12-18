package provisioner

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const osUpdateLibcGuardTasks = "ansible/collections/ansible_collections/frameworks/infra/roles/node_baseline/tasks/os_update_libc_guard.yml"

// PostgreSQL versions libc collations by the C library's upstream version, so cluster os update refuses an upgrade
// that changes it and passes the point releases a distribution ships within one upstream version.
func TestOSUpdateRefusesToMoveTheCLibrary(t *testing.T) {
	var plays []struct {
		Tasks []struct {
			Name  string    `yaml:"name"`
			Block []pinTask `yaml:"block"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, osUpdatePlaybook)), &plays); err != nil {
		t.Fatal(err)
	}
	var block []pinTask
	for _, task := range plays[0].Tasks {
		if task.Name == "OS update | host run" {
			block = task.Block
		}
	}
	simulate := taskIndex(block, func(task pinTask) bool { return task.Name == "Simulate the package upgrade" })
	guard := taskIndex(block, func(task pinTask) bool {
		role, ok := task.Raw["ansible.builtin.include_role"].(map[string]any)
		return ok && role["tasks_from"] == "os_update_libc_guard.yml"
	})
	upgrade := taskIndex(block, func(task pinTask) bool { return task.Name == "Upgrade packages" })
	if simulate < 0 || guard < 0 || upgrade < 0 || simulate > guard || guard > upgrade {
		t.Fatalf("the playbook must run os_update_libc_guard.yml between the simulation and the upgrade (simulate=%d guard=%d upgrade=%d)", simulate, guard, upgrade)
	}
	vars, _ := block[guard].Raw["vars"].(map[string]any)
	if vars["os_update_simulated_lines"] != "{{ os_update_simulation.stdout_lines }}" {
		t.Fatalf("the guard must read the simulation of the same upgrade: %v", vars)
	}

	cases := []struct {
		name    string
		lines   []string
		refused string
	}{
		{name: "point release", lines: []string{
			"Inst libc6 [2.39-0ubuntu8.8] (2.39-0ubuntu8.9 Ubuntu:24.04/noble-updates [amd64])",
			"Inst libc-bin [2.39-0ubuntu8.8] (2.39-0ubuntu8.9 Ubuntu:24.04/noble-updates [amd64])",
			"Conf libc6 (2.39-0ubuntu8.9 Ubuntu:24.04/noble-updates [amd64])",
		}},
		{name: "Debian security update", lines: []string{"Inst libc6:amd64 [2.36-9+deb12u9] (2.36-9+deb12u10 Debian-Security:12/stable-security [amd64])"}},
		{name: "no C library change", lines: []string{"Inst libssl3t64 [3.0.13-0ubuntu3.5] (3.0.13-0ubuntu3.6 Ubuntu:24.04/noble-updates [amd64])"}},
		{name: "upstream change", lines: []string{"Inst libc6 [2.39-0ubuntu8.9] (2.41-6ubuntu1 Ubuntu:25.04/plucky [amd64])"}, refused: "libc6 2.39 -> 2.41"},
		{name: "architecture-qualified upstream change", lines: []string{"Inst libc6:amd64 [2.36-9+deb12u10] (2.41-12 Debian:13/stable [amd64])"}, refused: "libc6:amd64 2.36 -> 2.41"},
		{name: "epoch on the candidate", lines: []string{"Inst libc6 [2.39-0ubuntu8.9] (1:2.40-1 local [amd64])"}, refused: "libc6 2.39 -> 2.40"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, output, err := runTaskFile(t, osUpdateLibcGuardTasks, map[string]any{"os_update_simulated_lines": tc.lines}, "true", "")
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("guard refused an upgrade that keeps the C library's upstream version: %v\n%s", err, output)
				}
				return
			}
			if err == nil {
				t.Fatalf("guard allowed %v", tc.lines)
			}
			if !strings.Contains(output, tc.refused) || !strings.Contains(output, "REFRESH COLLATION") {
				t.Fatalf("refusal does not name %q and the remediation:\n%s", tc.refused, output)
			}
		})
	}
}
