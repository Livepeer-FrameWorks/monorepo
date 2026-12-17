package provisioner

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// edgeRoleNodeTuningInclude is one include_role of node_tuning in the edge
// role, with the tags and conditions of the task and its enclosing blocks.
type edgeRoleNodeTuningInclude struct {
	tags []string
	when []string
}

// edgeRoleNodeTuningIncludes walks the edge role's tasks/main.yml and the
// task files it imports, through blocks, and returns every node_tuning
// include by tasks_from.
func edgeRoleNodeTuningIncludes(t *testing.T) map[string]edgeRoleNodeTuningInclude {
	t.Helper()
	out := map[string]edgeRoleNodeTuningInclude{}
	var walk func(file string, tasks []map[string]any, inherited edgeRoleNodeTuningInclude)
	load := func(file string) []map[string]any {
		var tasks []map[string]any
		if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"edge/tasks/"+file)), &tasks); err != nil {
			t.Fatalf("parse edge/tasks/%s: %v", file, err)
		}
		return tasks
	}
	walk = func(file string, tasks []map[string]any, inherited edgeRoleNodeTuningInclude) {
		for _, task := range tasks {
			scope := edgeRoleNodeTuningInclude{
				tags: append(slices.Clone(inherited.tags), stringList(task["tags"])...),
				when: append(slices.Clone(inherited.when), stringList(task["when"])...),
			}
			if block, ok := task["block"].([]any); ok {
				walk(file, toTaskList(block), scope)
				continue
			}
			if imported, ok := task["ansible.builtin.import_tasks"].(string); ok {
				walk(imported, load(imported), scope)
				continue
			}
			include, ok := task["ansible.builtin.include_role"].(map[string]any)
			if !ok || include["name"] != "frameworks.infra.node_tuning" {
				continue
			}
			from, _ := include["tasks_from"].(string)
			out[from] = scope
		}
	}
	walk("main.yml", load("main.yml"), edgeRoleNodeTuningInclude{})
	return out
}

func stringList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func toTaskList(items []any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// Production edges kept a stale /etc/sysctl.d/90-frameworks-baseline.conf
// (ip_local_port_range 10000 65535) because node_tuning ran only in a
// separate provision step that a node whose edge role was in sync never
// reached. The host baseline is part of the edge role, under the tags its
// check-mode precheck runs, so every `edge provision` converges it.
func TestEdgeRoleAppliesHostBaseline(t *testing.T) {
	includes := edgeRoleNodeTuningIncludes(t)
	for _, from := range []string{"obsolete.yml", "sysctl.yml", "limits.yml", "resolved.yml"} {
		inc, ok := includes[from]
		if !ok {
			t.Errorf("edge role does not include node_tuning %s", from)
			continue
		}
		for _, tag := range append(slices.Clone(edgeCheckTags[:2]), "host_baseline") {
			if !slices.Contains(inc.tags, tag) {
				t.Errorf("edge include of node_tuning %s lacks tag %q: %v", from, tag, inc.tags)
			}
		}
		if slices.ContainsFunc(inc.when, func(w string) bool { return strings.Contains(w, "edge_host_policy") }) {
			t.Errorf("node_tuning %s is gated on the host policy; the host baseline applies to managed and self-hosted hosts: %v", from, inc.when)
		}
	}
	for _, from := range []string{"apt_policy.yml", "needrestart.yml", "timers.yml", "snapd.yml"} {
		inc, ok := includes[from]
		if !ok {
			t.Errorf("edge role does not include node_tuning %s for managed hosts", from)
			continue
		}
		if !slices.Contains(inc.when, "edge_host_policy == 'managed'") {
			t.Errorf("fleet OS policy node_tuning %s runs without edge_host_policy == 'managed': %v", from, inc.when)
		}
		if slices.Contains(inc.tags, "host_baseline") {
			t.Errorf("fleet OS policy node_tuning %s carries the host_baseline tag that `edge tune --write` runs", from)
		}
	}
}

// A host baseline change must never restart MistServer, Caddy or Helmsman or
// recreate the edge container: the node_tuning task files the edge role
// includes notify node_tuning's own handlers only.
func TestHostBaselineTasksNotifyNoMediaHandler(t *testing.T) {
	notify := regexp.MustCompile(`(?m)^\s*notify:\s*(.+)$`)
	for _, file := range []string{"obsolete.yml", "sysctl.yml", "limits.yml", "resolved.yml"} {
		content := readRepoFile(t, testRolesDir+"node_tuning/tasks/"+file)
		for _, m := range notify.FindAllStringSubmatch(content, -1) {
			if !strings.HasPrefix(strings.TrimSpace(m[1]), "Node_tuning | ") {
				t.Errorf("node_tuning %s notifies %q", file, m[1])
			}
		}
	}
}

// The edge provisioner no longer runs node_tuning as a step of its own: the
// edge role's single check-mode precheck covers all host state. Only the
// cluster NodeTuningProvisioner runs the node_tuning playbook.
func TestEdgeProvisionerRunsNoSeparateNodeTuningStep(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "node_tuning.go" {
			continue
		}
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "playbooks/node_tuning.yml") {
			t.Errorf("%s runs the node_tuning playbook; the edge role applies the host baseline", file)
		}
	}
}

// `sudo frameworks edge tune --write` runs playbooks/edge_host_baseline.yml
// with the host_baseline tag: the host baseline includes, none of the fleet
// OS policy (apt, needrestart, timers, snapd) and nothing of the edge stack.
func TestEdgeHostBaselinePlaybookRunsOnlyTheHostBaseline(t *testing.T) {
	tasks := playbookTasksUnderTags(t, "playbooks/edge_host_baseline.yml", []string{"host_baseline"},
		map[string]any{"edge_host_policy": HostPolicyManaged})
	tasks = slices.DeleteFunc(tasks, func(name string) bool { return strings.HasPrefix(name, "play #") })
	want := []string{
		"Edge host baseline | obsolete host files",
		"Edge host baseline | sysctl baseline",
		"Edge host baseline | limits baseline",
		"Edge host baseline | resolver listener policy",
	}
	if !slices.Equal(tasks, want) {
		t.Fatalf("host_baseline tasks = %q, want %q", tasks, want)
	}
}

func TestEdgeDNSOnly(t *testing.T) {
	tasks := playbookTasksUnderTags(t, "playbooks/edge_host_baseline.yml", []string{"edge_dns"}, map[string]any{})
	tasks = slices.DeleteFunc(tasks, func(name string) bool { return strings.HasPrefix(name, "play #") })
	if len(tasks) == 0 {
		t.Fatal("no DNS tasks selected for live edge")
	}
	for _, task := range tasks {
		if !strings.Contains(task, "Edge DNS |") {
			t.Fatalf("unrelated task selected for a DNS change: %s", task)
		}
	}
}

func TestEdgeDNSLinkPolicy(t *testing.T) {
	root := repoAnsibleDir(t)
	test := filepath.Join(root, "collections/ansible_collections/frameworks/infra/roles/edge/molecule/default/test_link_dns.py")
	cmd := exec.CommandContext(t.Context(), "python3", "-B", test)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DNS policy tests: %v\n%s", err, data)
	}
}
