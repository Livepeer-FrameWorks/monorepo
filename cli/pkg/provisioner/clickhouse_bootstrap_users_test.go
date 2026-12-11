//go:build schema_verify

package provisioner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"gopkg.in/yaml.v3"
)

// The baseline creates the tenant_dim dictionary over the quartermaster_pg
// named collection. Since ClickHouse 26.8.53.6 (and 26.3.78.10), CREATE
// DICTIONARY requires the NAMED COLLECTION grant on the source's collection,
// which an XML-defined user holds only with named_collection_control. The
// stock image's default user has it, so the other real-engine harnesses never
// notice; these apply the baseline as the users compose and the clickhouse
// role actually bootstrap with.
func TestClickHouseBaselineAppliesAsShippedBootstrapUsers(t *testing.T) {
	requireDocker(t)
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	image := infrastructureHarnessImage(t, "clickhouse")
	baseline, err := dbsql.Content.ReadFile("clickhouse/periscope.sql")
	if err != nil {
		t.Fatalf("read ClickHouse baseline: %v", err)
	}

	t.Run("compose", func(t *testing.T) {
		var compose struct {
			Services map[string]yaml.Node `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(readRepoFile(t, "docker-compose.yml")), &compose); err != nil {
			t.Fatalf("parse docker-compose.yml: %v", err)
		}
		node, ok := compose.Services["clickhouse"]
		if !ok {
			t.Fatal("docker-compose.yml has no clickhouse service")
		}
		var service struct {
			Volumes     []string          `yaml:"volumes"`
			Environment map[string]string `yaml:"environment"`
		}
		if err := node.Decode(&service); err != nil {
			t.Fatalf("parse the clickhouse service: %v", err)
		}
		// Mounts and environment as compose gives them, except that the
		// data volume is a tmpfs and the init script is applied below, after
		// the server is up, so a failure surfaces as the client's error.
		name := uniqueContainerName("fw-sv-ch-compose-users")
		args := []string{"run", "-d", "--name", name}
		var initScript string
		for _, volume := range service.Volumes {
			parts := strings.Split(volume, ":")
			if len(parts) < 2 {
				t.Fatalf("unexpected clickhouse volume %q", volume)
			}
			source, target := parts[0], parts[1]
			switch {
			case strings.HasPrefix(target, "/docker-entrypoint-initdb.d/"):
				initScript = filepath.Join(root, source)
			case strings.HasPrefix(source, "./"):
				args = append(args, "-v", filepath.Join(root, source)+":"+target+":ro")
			default:
				args = append(args, "--tmpfs", target)
			}
		}
		if initScript == "" {
			t.Fatal("docker-compose.yml no longer bootstraps the ClickHouse schema through docker-entrypoint-initdb.d")
		}
		for key, value := range service.Environment {
			args = append(args, "-e", key+"="+value)
		}
		// The entrypoint runs the init scripts as CLICKHOUSE_USER.
		auth := []string{"--user", service.Environment["CLICKHOUSE_USER"], "--password", service.Environment["CLICKHOUSE_PASSWORD"]}
		startBootstrapContainer(t, name, append(args, image), auth)
		script, err := os.ReadFile(initScript)
		if err != nil {
			t.Fatalf("read compose init script: %v", err)
		}
		applyBaselineAs(t, name, string(script), auth...)
	})

	t.Run("clickhouse role", func(t *testing.T) {
		const password = "role-default-password"
		dir := t.TempDir()
		// The default user as idealista.clickhouse renders
		// frameworks_clickhouse_default_users: no grants, no access flags.
		usersXML := `<clickhouse>
  <profiles><default></default></profiles>
  <users>
    <default>
      <password>` + password + `</password>
      <networks><ip>::1</ip><ip>127.0.0.1</ip></networks>
      <profile>default</profile>
      <quota>default</quota>
    </default>
  </users>
  <quotas><default></default></quotas>
</clickhouse>
`
		usersPath := filepath.Join(dir, "users.xml")
		if err := os.WriteFile(usersPath, []byte(usersXML), 0o644); err != nil {
			t.Fatalf("write users.xml: %v", err)
		}
		name := uniqueContainerName("fw-sv-ch-role-users")
		args := []string{"run", "-d", "--name", name,
			"-e", "CLICKHOUSE_SKIP_USER_SETUP=1",
			"--tmpfs", "/var/lib/clickhouse",
			"-v", usersPath + ":/etc/clickhouse-server/users.xml:ro",
			// Keeper for the Replicated baseline and the named collections
			// the role renders from the manifest.
			"-v", filepath.Join(root, "infrastructure", "clickhouse", "config.xml") + ":/etc/clickhouse-server/config.d/zz-keeper.xml:ro",
		}
		// Every static users.d drop-in the role writes; templated ones
		// (the analytics user) do not touch the default user.
		for i, task := range readRoleTasks(t, clickhouseRoleDir+"tasks/install.yml") {
			copyArgs, ok := task.Raw["ansible.builtin.copy"].(map[string]any)
			if !ok {
				continue
			}
			dest, _ := copyArgs["dest"].(string)
			content, _ := copyArgs["content"].(string)
			if !strings.HasPrefix(dest, "/etc/clickhouse-server/users.d/") || strings.Contains(content, "{{") || strings.Contains(content, "{%") {
				continue
			}
			path := filepath.Join(dir, "dropin-"+filepath.Base(dest))
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("write drop-in %d: %v", i, err)
			}
			args = append(args, "-v", path+":"+dest+":ro")
		}
		startBootstrapContainer(t, name, append(args, image), []string{"--password", password})
		// tasks/schema.yml applies the baseline as the default user.
		applyBaselineAs(t, name, string(baseline), "--password", password)
	})
}

func startBootstrapContainer(t *testing.T, name string, runArgs, auth []string) {
	t.Helper()
	rmContainer(t, name)
	if _, err := docker(t, "", runArgs...); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(func() { rmContainer(t, name) })
	deadline := time.Now().Add(90 * time.Second)
	for {
		probe := append([]string{"exec", name, "clickhouse-client"}, auth...)
		if out, err := docker(t, "", append(probe, "-q", "SELECT 1")...); err == nil && strings.TrimSpace(out) == "1" {
			return
		}
		if time.Now().After(deadline) {
			logs, _ := docker(t, "", "logs", "--tail", "40", name)
			t.Fatalf("%s did not become ready in time:\n%s", name, logs)
		}
		time.Sleep(time.Second)
	}
}

func applyBaselineAs(t *testing.T, name, sql string, auth ...string) {
	t.Helper()
	apply := append(append([]string{"exec", "-i", name, "clickhouse-client"}, auth...), "--multiquery")
	if out, err := docker(t, sql, apply...); err != nil {
		t.Fatalf("apply the baseline as the bootstrap user: %v\noutput: %s", err, out)
	}
	query := append(append([]string{"exec", name, "clickhouse-client"}, auth...), "-q",
		"SELECT countIf(name = 'tenant_dim'), countIf(name = 'network_observations') FROM system.tables WHERE database = 'periscope'")
	out, err := docker(t, "", query...)
	if err != nil {
		t.Fatalf("list periscope objects: %v", err)
	}
	if got := strings.Join(strings.Fields(out), " "); got != "1 1" {
		t.Fatalf("tenant_dim and network_observations present = %q, want \"1 1\"", got)
	}
}
