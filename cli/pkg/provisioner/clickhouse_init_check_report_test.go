package provisioner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Each ansible-playbook run draws its own Python string hash seed, so a
// database list that passes through a set comes out in a different order per
// run. Rendering the role's check-mode report under fixed seeds makes that
// order dependence fail every time instead of on half of the hosts.
func TestClickHouseInitCheckReportKeepsDeclaredDatabaseOrder(t *testing.T) {
	if _, err := exec.LookPath("ansible-playbook"); err != nil {
		t.Skip("ansible-playbook not available")
	}
	var tasks []map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/clickhouse/tasks/init.yml")), &tasks); err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	for _, task := range tasks {
		if task["name"] == "Report pending database creation under --check" {
			report = task
		}
	}
	if report == nil {
		t.Fatal("init.yml has no check-mode database report task")
	}
	play := []map[string]any{{
		"hosts":        "localhost",
		"gather_facts": false,
		"vars": map[string]any{
			"clickhouse_databases": []string{"analytics", "tenants", "periscope", "billing"},
			"ch_db_list":           map[string]any{"stdout_lines": []string{"INFORMATION_SCHEMA", "default", "periscope", "system"}},
		},
		"tasks": []map[string]any{report},
	}}
	content, err := yaml.Marshal(play)
	if err != nil {
		t.Fatal(err)
	}
	playbook := filepath.Join(t.TempDir(), "report.yml")
	if err = os.WriteFile(playbook, content, 0o600); err != nil {
		t.Fatal(err)
	}
	want := `"ClickHouse would create analytics, tenants, billing"`
	for seed := range 8 {
		cmd := exec.CommandContext(t.Context(), "ansible-playbook", "--check", "-i", "localhost,", "-c", "local", playbook)
		cmd.Env = append(os.Environ(), "ANSIBLE_NOCOLOR=1", fmt.Sprintf("PYTHONHASHSEED=%d", seed))
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("ansible-playbook with PYTHONHASHSEED=%d: %v\n%s", seed, runErr, output)
		}
		if !strings.Contains(string(output), want) {
			t.Fatalf("PYTHONHASHSEED=%d: check-mode report does not list the missing databases in declared order, want %s:\n%s", seed, want, output)
		}
	}
}
