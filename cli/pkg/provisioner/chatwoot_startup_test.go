package provisioner

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func requireDockerCompose(t *testing.T) {
	t.Helper()
	if err := exec.CommandContext(t.Context(), "docker", "compose", "version").Run(); err != nil {
		skipUnlessCI(t, "docker compose not available: %v", err)
	}
}

// composeConfigService returns a service of the project in dir as Docker
// Compose resolves it, and what Compose wrote to stderr. Only the Compose CLI
// runs; no container starts.
func composeConfigService(t *testing.T, dir, service string) (command []string, environment map[string]string, stderr string) {
	t.Helper()
	requireDockerCompose(t)
	cmd := exec.CommandContext(t.Context(), "docker", "compose", "--project-directory", dir, "-f", filepath.Join(dir, "docker-compose.yml"), "config", "--format", "json")
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker compose config: %v\n%s", err, stderrBuf.String())
	}
	var config struct {
		Services map[string]struct {
			Command     []string          `json:"command"`
			Environment map[string]string `json:"environment"`
		} `json:"services"`
	}
	if err = json.Unmarshal(out, &config); err != nil {
		t.Fatalf("parse docker compose config: %v", err)
	}
	// `config` prints a file Compose can load again, so it doubles every
	// literal dollar sign.
	for _, word := range config.Services[service].Command {
		command = append(command, strings.ReplaceAll(word, "$$", "$"))
	}
	environment = map[string]string{}
	for name, value := range config.Services[service].Environment {
		environment[name] = strings.ReplaceAll(value, "$$", "$")
	}
	return command, environment, stderrBuf.String()
}

var chatwootStartupEnv = map[string]string{
	"REDIS_URL":         "redis://:made-up-redis-pw@made-up-redis-host:6380",
	"POSTGRES_HOST":     "made-up-pg-host",
	"POSTGRES_PORT":     "54329",
	"POSTGRES_USERNAME": "made-up-pg-user",
	"POSTGRES_PASSWORD": "made-up-pg-pw",
	"POSTGRES_DATABASE": "made-up-pg-db",
}

// chatwootStartupCommand renders the role's Compose file and returns the web
// container's command as Compose saves it in the container.
func chatwootStartupCommand(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	rendered := renderRoleTemplate(t, "chatwoot/templates/compose.yml.j2", map[string]any{
		"chatwoot_image":         "made-up.invalid/chatwoot:1",
		"chatwoot_port":          18092,
		"chatwoot_publish_addrs": []string{"127.0.0.1"},
	})
	var env strings.Builder
	for name, value := range chatwootStartupEnv {
		env.WriteString(name + "=" + value + "\n")
	}
	for name, content := range map[string]string{"docker-compose.yml": rendered, ".env": env.String()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command, _, _ := composeConfigService(t, dir, "chatwoot")
	if len(command) != 1 {
		t.Fatalf("chatwoot command has %d words, want one shell script", len(command))
	}
	return command[0]
}

type chatwootStartupRun struct {
	output  string // everything the container would log
	argv    string // the arguments of every process the script started, in order
	psqlEnv string
	psqlSQL string
	err     error
}

// runChatwootStartup runs the saved command with recorded stand-ins for bundle,
// psql and sleep. The Redis check runs in real Ruby against a client that
// parses its URL and fails redisFailures times; sleepLimit ends the wait loop.
func runChatwootStartup(t *testing.T, redisURL string, redisFailures, psqlExit, sleepLimit string) chatwootStartupRun {
	t.Helper()
	ruby, err := exec.LookPath("ruby")
	if err != nil {
		skipUnlessCI(t, "ruby not available")
	}
	script := chatwootStartupCommand(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	files := map[string]string{
		"bundle": "#!/bin/sh\necho \"bundle $*\" >> '" + log + "'\n[ \"$2\" = ruby ] || exit 0\nshift 2\nexec '" + ruby + "' -I '" + dir + "' \"$@\"\n",
		"psql": "#!/bin/sh\necho \"psql $*\" >> '" + log + "'\n" +
			"echo \"$PGHOST $PGPORT $PGUSER $PGDATABASE $PGPASSWORD\" > '" + dir + "/psql-env'\ncat > '" + dir + "/psql-sql'\nexit " + psqlExit + "\n",
		"sleep": "#!/bin/sh\necho \"sleep $*\" >> '" + log + "'\n[ \"$(grep -c '^sleep' '" + log + "')\" -lt " + sleepLimit + " ]\n",
		"redis.rb": `require "uri"
class Redis
  class CannotConnectError < StandardError; end
  def initialize(url:)
    @url = url
    URI.parse(url)
  end
  def ping
    counter = File.join(__dir__, "pings")
    pings = File.exist?(counter) ? File.read(counter).to_i : 0
    File.write(counter, (pings + 1).to_s)
    raise CannotConnectError, "Connection refused (#{@url})" if pings < ` + redisFailures + `
  end
end
`,
	}
	for name, content := range files {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	for name, value := range chatwootStartupEnv {
		if name == "REDIS_URL" {
			value = redisURL
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	output, runErr := cmd.CombinedOutput()
	read := func(name string) string {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		return string(raw)
	}
	return chatwootStartupRun{output: string(output), argv: read("argv"), psqlEnv: strings.TrimSpace(read("psql-env")), psqlSQL: read("psql-sql"), err: runErr}
}

func stepNames(argv string) []string {
	var steps []string
	for _, line := range strings.Split(argv, "\n") {
		switch {
		case strings.HasPrefix(line, "bundle exec ruby"):
			steps = append(steps, "redis")
		case strings.HasPrefix(line, "sleep"):
			steps = append(steps, "sleep")
		case strings.HasPrefix(line, "psql"):
			steps = append(steps, "psql")
		case strings.HasPrefix(line, "bundle exec rails "):
			steps = append(steps, strings.Fields(line)[3])
		}
	}
	return steps
}

// The container's log is readable by anyone who may read Docker logs, and a
// Redis URL carries the password.
func TestChatwootRedisWaitDoesNotPrintTheRedisURL(t *testing.T) {
	for _, tc := range []struct {
		name, url, failures, sleepLimit, wantLog string
		wantSteps                                string
		wantFailure                              bool
	}{
		{"redis not ready yet", chatwootStartupEnv["REDIS_URL"], "2", "9", "Redis::CannotConnectError", "redis sleep redis sleep redis psql db:chatwoot_prepare runner s", false},
		{"invalid URL", "redis://:made-up redis-pw@made-up-redis-host:6380", "0", "2", "URI::InvalidURIError", "redis sleep redis sleep", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runChatwootStartup(t, tc.url, tc.failures, "0", tc.sleepLimit)
			for _, private := range []string{"redis-pw", "made-up-redis-host", "6380"} {
				if strings.Contains(run.output, private) {
					t.Errorf("startup log contains %q:\n%s", private, run.output)
				}
			}
			for _, want := range []string{"Waiting for Redis", tc.wantLog} {
				if !strings.Contains(run.output, want) {
					t.Errorf("startup log missing %q:\n%s", want, run.output)
				}
			}
			if got := strings.Join(stepNames(run.argv), " "); got != tc.wantSteps {
				t.Errorf("startup steps = %q, want %q", got, tc.wantSteps)
			}
			if (run.err != nil) != tc.wantFailure {
				t.Errorf("startup error = %v, want failure %v", run.err, tc.wantFailure)
			}
		})
	}
}

// Compose replaces ${NAME} in a command before it creates the container, so
// the value would be saved in the container's configuration and shown in the
// arguments of its first process.
func TestChatwootCommandKeepsSettingsOutOfSavedCommandAndArguments(t *testing.T) {
	// Needs no Ruby, so it still runs where the startup runs below are skipped.
	script := chatwootStartupCommand(t)
	for name, value := range chatwootStartupEnv {
		if strings.Contains(script, value) {
			t.Errorf("the saved command contains the value of %s", name)
		}
	}
	run := runChatwootStartup(t, chatwootStartupEnv["REDIS_URL"], "0", "0", "9")
	for name, value := range chatwootStartupEnv {
		if strings.Contains(run.argv, value) {
			t.Errorf("process arguments contain the value of %s:\n%s", name, run.argv)
		}
	}
	if run.err != nil {
		t.Fatalf("startup failed: %v\n%s", run.err, run.output)
	}
	if got, want := strings.Join(stepNames(run.argv), " "), "redis psql db:chatwoot_prepare runner s"; got != want {
		t.Errorf("startup steps = %q, want %q", got, want)
	}
	if want := "made-up-pg-host 54329 made-up-pg-user made-up-pg-db made-up-pg-pw"; run.psqlEnv != want {
		t.Errorf("psql connection settings = %q, want %q", run.psqlEnv, want)
	}
	if !strings.Contains(run.argv, "psql -v ON_ERROR_STOP=1") || strings.Count(run.psqlSQL, `\gexec`) != 2 {
		t.Errorf("psql must run both statements and stop on an error; argv:\n%s\nSQL:\n%s", run.argv, run.psqlSQL)
	}

	failed := runChatwootStartup(t, chatwootStartupEnv["REDIS_URL"], "0", "3", "9")
	var exitErr *exec.ExitError
	if !errors.As(failed.err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("startup error after a psql failure = %v, want exit status 3", failed.err)
	}
	if got := strings.Join(stepNames(failed.argv), " "); got != "redis psql" {
		t.Errorf("startup steps after a psql failure = %q, want \"redis psql\"", got)
	}
}
