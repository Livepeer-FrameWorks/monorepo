package provisioner

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Production edges were installed by `edge provision`, whose enrolled-node
// drift check runs only the edge role: they never received node_tuning's
// resolver policy, so systemd-resolved answered LLMNR on 0.0.0.0:5355 and
// [::]:5355, and an unplugged second NIC left systemd-networkd-wait-online
// failed after every boot. The edge role carries both policies under the
// tags its drift check and apply run.
func TestEdgeRoleAppliesHostListenerAndBootUnitPolicies(t *testing.T) {
	var tasks []map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"edge/tasks/main.yml")), &tasks); err != nil {
		t.Fatal(err)
	}
	included := map[string][]any{}
	for _, task := range tasks {
		include, ok := task["ansible.builtin.include_role"].(map[string]any)
		if !ok || include["name"] != "frameworks.infra.node_tuning" {
			continue
		}
		from, _ := include["tasks_from"].(string)
		tags, _ := task["tags"].([]any)
		included[from] = tags
	}
	for _, from := range []string{"resolved.yml", "network_wait_online.yml", "cloud_init_hotplug.yml"} {
		tags, ok := included[from]
		if !ok {
			t.Errorf("edge role does not include node_tuning %s", from)
			continue
		}
		for _, tag := range edgeCheckTags[:2] {
			if !slices.Contains(tags, any(tag)) {
				t.Errorf("edge include of node_tuning %s lacks tag %q (drift check tags %v): %v", from, tag, edgeCheckTags, tags)
			}
		}
	}
}

// Cluster hosts converge node_tuning under the provision tags; both boot-unit
// policies run there.
func TestNodeTuningBootUnitPoliciesRunUnderProvisionTags(t *testing.T) {
	main := readRepoFile(t, testRolesDir+"node_tuning/tasks/main.yml")
	for _, want := range []string{"import_tasks: network_wait_online.yml", "import_tasks: cloud_init_hotplug.yml"} {
		if !strings.Contains(main, want) {
			t.Errorf("node_tuning main.yml lacks %q", want)
		}
	}
	tasks := playbookTasksUnderTags(t, "playbooks/node_tuning.yml", provisionTags, nil)
	for _, want := range []string{
		"Node_tuning | wait for any routable link at boot",
		"Node_tuning | limit cloud-init network updates to first boot",
		"Node_tuning | remove the cloud-init network hotplug hook",
	} {
		if !slices.Contains(tasks, want) {
			t.Errorf("provision tags %v do not run %q", provisionTags, want)
		}
	}
}

// The wait-online drop-in replaces the unit's command with one that waits for
// any routable link, and cloud-init's network updates stay at first boot.
func TestNodeTuningBootUnitPolicyContent(t *testing.T) {
	var waitOnline []map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"node_tuning/tasks/network_wait_online.yml")), &waitOnline); err != nil {
		t.Fatal(err)
	}
	var dropIn string
	for _, task := range waitOnline {
		if task["name"] == "Node_tuning | wait for any routable link at boot" {
			copyArgs, _ := task["ansible.builtin.copy"].(map[string]any)
			dropIn, _ = copyArgs["content"].(string)
		}
	}
	if dropIn != "[Service]\nExecStart=\nExecStart=/usr/lib/systemd/systemd-networkd-wait-online --any\n" {
		t.Errorf("wait-online drop-in = %q", dropIn)
	}

	var hotplug []map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"node_tuning/tasks/cloud_init_hotplug.yml")), &hotplug); err != nil {
		t.Fatal(err)
	}
	var cfg string
	for _, task := range hotplug {
		if task["name"] == "Node_tuning | limit cloud-init network updates to first boot" {
			copyArgs, _ := task["ansible.builtin.copy"].(map[string]any)
			cfg, _ = copyArgs["content"].(string)
		}
	}
	var parsed struct {
		Updates struct {
			Network struct {
				When []string `yaml:"when"`
			} `yaml:"network"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal([]byte(cfg), &parsed); err != nil {
		t.Fatalf("cloud-init config %q: %v", cfg, err)
	}
	if !slices.Equal(parsed.Updates.Network.When, []string{"boot-new-instance"}) {
		t.Errorf("cloud-init network update events = %v, want [boot-new-instance]", parsed.Updates.Network.When)
	}
}
