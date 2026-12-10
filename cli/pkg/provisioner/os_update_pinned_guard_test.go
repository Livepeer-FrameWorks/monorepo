package provisioner

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	osUpdatePlaybook         = "ansible/playbooks/cluster_os_update.yml"
	osUpdatePinnedGuardTasks = "ansible/collections/ansible_collections/frameworks/infra/roles/node_baseline/tasks/os_update_pinned_guard.yml"
)

// apt-get keeps held packages back, but a host provisioned before the holds
// existed has none, so cluster os update refuses any upgrade that would change
// a held or pinned package rather than upgrading it.
func TestOSUpdateRefusesToChangePinnedPackages(t *testing.T) {
	var plays []struct {
		Vars  map[string]any `yaml:"vars"`
		Tasks []struct {
			Name  string         `yaml:"name"`
			Block []pinTask      `yaml:"block"`
			Raw   map[string]any `yaml:",inline"`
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
	upgrade := taskIndex(block, func(task pinTask) bool { return task.Name == "Upgrade packages" })
	guard := taskIndex(block, func(task pinTask) bool {
		role, ok := task.Raw["ansible.builtin.include_role"].(map[string]any)
		return ok && role["tasks_from"] == "os_update_pinned_guard.yml"
	})
	simulate := taskIndex(block, func(task pinTask) bool { return task.Name == "Simulate the package upgrade" })
	if upgrade < 0 || guard < 0 || simulate < 0 || simulate > guard || guard > upgrade {
		t.Fatalf("the playbook must simulate the upgrade and run os_update_pinned_guard.yml before upgrading (simulate=%d guard=%d upgrade=%d)", simulate, guard, upgrade)
	}
	apt, _ := block[upgrade].Raw["ansible.builtin.apt"].(map[string]any)
	if apt["force_apt_get"] != true {
		t.Fatalf("the upgrade must run apt-get, the tool the simulation runs: %v", apt)
	}
	if _, ok := apt["allow_change_held_packages"]; ok {
		t.Fatalf("the upgrade must not change held packages: %v", apt)
	}
	argv, _ := block[simulate].Raw["ansible.builtin.command"].(map[string]any)
	argvText, _ := argv["argv"].(string)
	for _, want := range []string{"'--simulate'", "'dist-upgrade'", "'upgrade', '--with-new-pkgs'", "'--auto-remove'"} {
		if !strings.Contains(argvText, want) {
			t.Fatalf("simulation argv %q lacks %s", argvText, want)
		}
	}
	pinned, _ := plays[0].Vars["os_update_pinned_packages"].([]any)
	for _, pkg := range []string{"clickhouse-client", "clickhouse-common-static", "clickhouse-server", "clickhouse-keeper"} {
		if !slices.Contains(pinned, any(pkg)) {
			t.Fatalf("os_update_pinned_packages %v lacks %s", pinned, pkg)
		}
	}

	simulation := []string{
		"Inst libssl3t64 [3.0.13-0ubuntu3.5] (3.0.13-0ubuntu3.6 Ubuntu:24.04/noble-updates [amd64])",
		"Conf libssl3t64 (3.0.13-0ubuntu3.6 Ubuntu:24.04/noble-updates [amd64])",
	}
	cases := []struct {
		name    string
		lines   []string
		held    []string
		refused []string
	}{
		{name: "ordinary upgrade", lines: simulation},
		{name: "unheld pinned package", lines: append(slices.Clone(simulation),
			"Inst clickhouse-common-static [26.3.10.62] (26.8.60.11 ClickHouse:lts [amd64])",
			"Inst clickhouse-server [26.3.10.62] (26.8.60.11 ClickHouse:lts [amd64])"),
			refused: []string{"clickhouse-common-static [26.3.10.62] (26.8.60.11", "clickhouse-server [26.3.10.62] (26.8.60.11"}},
		{name: "removed pinned package", lines: []string{"Remv clickhouse-client [26.3.10.62]"}, refused: []string{"Remv clickhouse-client [26.3.10.62]"}},
		{name: "held package", lines: []string{"Inst postgresql-18 [18.1-1.pgdg24.04+1] (18.2-1.pgdg24.04+1 PGDG [amd64])"}, held: []string{"postgresql-18"},
			refused: []string{"postgresql-18 [18.1-1.pgdg24.04+1]"}},
		{name: "package named like a pinned one", lines: []string{"Inst clickhouse-server-extra [1] (2 x [amd64])"}},
		{name: "architecture-qualified pinned package", lines: []string{"Inst clickhouse-server:amd64 [26.3.10.62] (26.8.60.11 ClickHouse:lts [amd64])"},
			refused: []string{"clickhouse-server:amd64"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, output, err := runTaskFile(t, osUpdatePinnedGuardTasks, map[string]any{
				"os_update_simulated_lines": tc.lines,
				"os_update_held_packages":   tc.held,
				"os_update_pinned_packages": pinned,
			}, "true", "")
			if len(tc.refused) == 0 {
				if err != nil {
					t.Fatalf("guard refused an upgrade that changes no pinned package: %v\n%s", err, output)
				}
				return
			}
			if err == nil {
				t.Fatalf("guard allowed %v", tc.lines)
			}
			for _, want := range tc.refused {
				if !strings.Contains(output, want) {
					t.Fatalf("refusal does not name %q:\n%s", want, output)
				}
			}
		})
	}
}
