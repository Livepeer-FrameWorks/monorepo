package provisioner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"gopkg.in/yaml.v3"
)

// composeStackTaskFile returns the tasks of one of the role's task files.
func composeStackTaskFile(t *testing.T, name string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(composeStackRolePath(t, "tasks", name))
	if err != nil {
		t.Fatal(err)
	}
	var tasks []map[string]any
	if err = yaml.Unmarshal(raw, &tasks); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return tasks
}

// composeStackInstallTasks returns the named top-level tasks of the role's
// install.yml, unchanged.
func composeStackInstallTasks(t *testing.T, names ...string) []map[string]any {
	t.Helper()
	var selected []map[string]any
	for _, task := range composeStackTaskFile(t, "install.yml") {
		if name, ok := task["name"].(string); ok && slices.Contains(names, name) {
			selected = append(selected, task)
		}
	}
	if len(selected) != len(names) {
		t.Fatalf("install.yml has %d of the tasks %q", len(selected), names)
	}
	return selected
}

// runComposeStackTasks runs tasks of the compose_stack role, with the role's
// own scripts and task files, at the highest verbosity the CLI uses. A bin directory goes first on PATH. Scripts named in omit are missing
// from the role. It returns Ansible's output, with the escapes of the JSON it
// prints undone, and whether the play failed.
func runComposeStackTasks(t *testing.T, tasks []map[string]any, vars map[string]any, bin string, omit ...string) (string, bool) {
	t.Helper()
	requireAnsiblePlaybook(t)
	ansibleDir := repoAnsibleDir(t)
	requirePinnedCollections(t, ansibleDir)
	dir := t.TempDir()
	role := filepath.Join(dir, "roles", "compose_stack")
	for _, path := range []string{filepath.Join(role, "tasks"), filepath.Join(role, "files")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"files", "tasks"} {
		entries, err := os.ReadDir(composeStackRolePath(t, kind))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() == "main.yml" || slices.Contains(omit, entry.Name()) {
				continue
			}
			if err = os.Symlink(composeStackRolePath(t, kind, entry.Name()), filepath.Join(role, kind, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(composeStackRolePath(t, "vars"), filepath.Join(role, "vars")); err != nil {
		t.Fatal(err)
	}
	encodedTasks, err := yaml.Marshal(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(role, "tasks", "main.yml"), encodedTasks, 0o600); err != nil {
		t.Fatal(err)
	}
	return runPlay(t, dir, "compose_stack", vars, bin)
}

// runPlay applies a role below dir to localhost.
func runPlay(t *testing.T, dir, role string, vars map[string]any, bin string) (string, bool) {
	t.Helper()
	return runPlayWithFlags(t, dir, role, vars, bin)
}

// runPlayWithFlags is runPlay with extra ansible-playbook flags.
func runPlayWithFlags(t *testing.T, dir, role string, vars map[string]any, bin string, flags ...string) (string, bool) {
	t.Helper()
	encodedVars, err := json.Marshal(vars)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"vars.json": string(encodedVars),
		"p.yml":     "- hosts: localhost\n  gather_facts: false\n  roles: [" + role + "]\n",
	} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{"-vvvv", "-i", "localhost,", "-c", "local",
		filepath.Join(dir, "p.yml"), "-e", "@" + filepath.Join(dir, "vars.json")}, flags...)
	cmd := exec.CommandContext(t.Context(), "ansible-playbook", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "ANSIBLE_NOCOLOR=1",
		"ANSIBLE_COLLECTIONS_PATH="+filepath.Join(repoAnsibleDir(t), ".cache", "collections"))
	if bin != "" {
		cmd.Env = append(cmd.Env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	raw, runErr := cmd.CombinedOutput()
	return strings.NewReplacer(`\\`, `\`, `\n`, "\n", `\"`, `"`).Replace(string(raw)), runErr != nil
}

func playChanged(output string) bool {
	match := regexp.MustCompile(`localhost\s+: ok=\d+\s+changed=(\d+)`).FindStringSubmatch(output)
	return match != nil && match[1] != "0"
}

func assertNoPrivateOutput(t *testing.T, output string) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "made-up-private") {
			t.Errorf("Ansible output contains private data: %.300s", line)
		}
	}
}

// fakeDocker answers every call the role makes, and those
// community.docker.docker_compose_v2 makes. Every answer that could carry
// private data carries a made-up-private marker. Files next to the script
// choose the answers: "rows" holds the container status, "<verb>-status" the
// exit status of a compose verb and "<verb>-output" its error output. After a
// verb whose "<verb>-changes" file exists, containers have a new start time.
//
// For the readiness check, "services" holds the current services ("web" when
// missing) and "ids" the container IDs. Its Nth read of the container states
// answers with "ready-N", else "ready", else three healthy web containers, and
// fails when "ready-fails-N" or "ready-fails" exists. "ps-fails-after-up" makes
// listing fail once docker compose up has run.
const fakeDocker = `#!/bin/sh
here=$(dirname "$0")
echo "$*" >> "$here/calls"
for arg in "$@"; do printf '%s\n' "$arg"; done > "$here/last-args"
list() {
  if [ -e "$here/ps-fails" ] || { [ -e "$here/ps-fails-after-up" ] && [ -e "$here/up-ran" ]; }; then
    echo "made-up-private-ps-error" >&2
    exit 1
  fi
  if [ -e "$here/ids" ]; then cat "$here/ids"; return; fi
  if [ -s "$here/rows" ] || [ -e "$here/inspect-fails" ]; then printf '%s\n' id-1 id-2 id-3; fi
}
verb() {
  echo "made-up-private-$1-output"
  echo "made-up-private-$1-warning" >&2
  if [ -e "$here/$1-output" ]; then cat "$here/$1-output" >&2; fi
  if [ -e "$here/$1-changes" ]; then : > "$here/changed"; fi
  if [ -e "$here/$1-status" ]; then exit "$(cat "$here/$1-status")"; fi
  exit 0
}
case " $* " in
  *" version "*) echo '{"Client":{"Version":"28.0.0"}}' ;;
  *" info "*) echo '{"ClientInfo":{"Plugins":[{"Name":"compose","Version":"v2.32.4"}]}}' ;;
  *" logs "*) echo "made-up-private-log-line" ;;
  *" compose "*" config --services "*)
    if [ -e "$here/services-fails" ]; then echo "made-up-private-services-error" >&2; exit 1; fi
    if [ -e "$here/services" ]; then cat "$here/services"; else echo web; fi ;;
  *" compose "*" config "*) verb config ;;
  *" compose "*" up "*)
    : > "$here/up-ran"
    if [ -e "$here/up-takes" ]; then echo $(($(cat "$here/now") + $(cat "$here/up-takes"))) > "$here/now"; fi
    verb up ;;
  *" compose "*" restart "*) verb restart ;;
  *" compose "*" stop "*) verb stop ;;
  *" compose "*" down "*) verb down ;;
  *" compose "*" pull "*) verb pull ;;
  *" compose "*" ps "*"--quiet "*) list ;;
  *" compose "*" ps "*)
    if [ -e "$here/ps-fails" ]; then echo "made-up-private-ps-error" >&2; exit 1; fi
    echo '{"ID":"1","Name":"a","Command":"made-up-private-command","Labels":"l=made-up-private-label","State":"running"}' ;;
  *" images "*) echo '[]' ;;
  *" ps "*) list ;;
  *" inspect "*)
    while [ $# -gt 0 ]; do
      if [ "$1" = --format ]; then format=$2; fi
      shift
    done
    case $format in
      *StartedAt*)
        if [ -e "$here/changed" ]; then echo "id-1 t2 running"; else echo "id-1 t1 running"; fi ;;
      *compose.oneoff*)
        printf '%s' "$format" > "$here/ready-format"
        echo read >> "$here/ready-reads"
        n=$(wc -l < "$here/ready-reads" | tr -d ' ')
        if [ -e "$here/ready-$n" ]; then
          cat "$here/ready-$n"
        elif [ -e "$here/ready" ]; then
          cat "$here/ready"
        else
          for _ in 1 2 3; do echo "False|running|healthy|0|web"; done
        fi
        if [ -e "$here/ready-fails" ] || [ -e "$here/ready-fails-$n" ]; then
          echo "made-up-private-ready-error" >&2
          exit 1
        fi
        exit 0 ;;
      *)
        printf '%s' "$format" > "$here/format"
        cat "$here/rows" ;;
    esac
    if [ -e "$here/inspect-fails" ]; then echo "made-up-private-inspect-error" >&2; exit 1; fi ;;
  *) echo "made-up-private-unexpected-call" >&2; exit 9 ;;
esac
`

// writeFakeDocker returns a directory with fakeDocker and the files that
// choose its answers.
func writeFakeDocker(t *testing.T, files map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func fakeDockerCalls(t *testing.T, bin string) string {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(bin, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(calls)
}

func writeComposeProject(t *testing.T, projectDir string) {
	t.Helper()
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "docker-compose.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func composeStackVars(projectDir string) map[string]any {
	return map[string]any{
		"compose_stack_name":         "made-up-stack",
		"compose_stack_project_dir":  projectDir,
		"compose_stack_recreate":     "auto",
		"compose_stack_wait":         true,
		"compose_stack_wait_timeout": 5,
		// Reached only when a status check passes; nothing listens there.
		"compose_stack_service":       map[string]any{},
		"compose_stack_pull":          "policy",
		"compose_stack_pull_attempts": 1,
	}
}

// failedApply runs the role's real apply block, rescue included, with docker
// compose up failing.
func failedApply(t *testing.T, projectDir string, files map[string]string, omit ...string) (output, calls, bin string) {
	t.Helper()
	writeComposeProject(t, projectDir)
	answers := map[string]string{"up-status": "14", "up-output": "{\"error\":true,\"message\":\"made-up-private-apply-error\"}\n"}
	for name, content := range files {
		answers[name] = content
	}
	bin = writeFakeDocker(t, answers)
	output, failed := runComposeStackTasks(t, composeStackInstallTasks(t, "Apply compose stack"), composeStackVars(projectDir), bin, omit...)
	if !failed {
		t.Errorf("the play succeeded after a failed apply:\n%s", output)
	}
	calls = fakeDockerCalls(t, bin)
	if !strings.Contains(calls, " up ") {
		t.Fatalf("docker compose up never ran; calls:\n%s\noutput:\n%s", calls, output)
	}
	return output, calls, bin
}

// A failed update's error ends up in terminals, CI logs and saved reports.
// Container logs, Compose output and container details can hold private data,
// so the error names each container's fixed status fields and how to read its
// logs on the host, and nothing else leaves the host.
func TestComposeStackFailedApplyReportsStatusWithoutPrivateOutput(t *testing.T) {
	rows := "/made-up-web|running|unhealthy|0|false|0|web\n" +
		"/made-up-worker|exited|none|137|true|3|worker\n" +
		"/made-up-odd|created|none|0|false|0|odd name's; $(id)\n"
	oddService := "odd name's; $(id)"
	for _, tc := range []struct {
		name  string
		files map[string]string
		omit  []string
		want  []string
	}{
		{"two services, a stopped container, no health check, an unusual service name", map[string]string{"rows": rows}, nil, []string{
			"service=web container=made-up-web state=running health=unhealthy exit_code=0 oom_killed=false restarts=0",
			"service=worker container=made-up-worker state=exited health=none exit_code=137 oom_killed=true restarts=3",
			"container=made-up-odd state=created health=none",
			"--tail 200 web",
			"--tail 200 worker",
		}},
		{"no containers", map[string]string{"rows": ""}, nil, []string{"No containers found", "--tail 200"}},
		{"containers cannot be listed", map[string]string{"rows": rows, "ps-fails": ""}, nil, []string{"Container status could not be read", "--tail 200"}},
		{"containers cannot be inspected", map[string]string{"rows": "", "inspect-fails": ""}, nil, []string{"Container status could not be read", "--tail 200"}},
		{"only some containers can be inspected", map[string]string{"rows": rows[:strings.Index(rows, "\n")+1], "inspect-fails": ""}, nil, []string{
			"service=web container=made-up-web state=running health=unhealthy",
			"could not be read",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "made up's stack")
			output, calls, bin := failedApply(t, projectDir, tc.files, tc.omit...)
			assertNoPrivateOutput(t, output)
			if strings.Contains(calls, " logs ") {
				t.Errorf("the rescue collected container logs; docker calls:\n%s", calls)
			}
			for _, want := range append(tc.want,
				"compose_stack[made-up-stack]: docker compose up failed with exit status 14: unknown cause") {
				if !strings.Contains(output, want) {
					t.Errorf("Ansible output missing %q", want)
				}
			}
			if t.Failed() {
				return
			}
			if _, err := os.Stat(filepath.Join(bin, "format")); err == nil {
				assertStatusFormatReadsFixedFields(t, bin)
			}
			// The printed command, pasted into a shell, reaches docker as intended.
			wantArgs := []string{"compose", "--project-directory", projectDir, "logs", "--no-color", "--tail", "200"}
			if tc.files["rows"] == rows && len(tc.files) == 1 {
				wantArgs = append(wantArgs, oddService)
			}
			if !printedCommandRunsAs(t, output, bin, wantArgs) {
				t.Errorf("no printed log command runs docker with the arguments %q", wantArgs)
			}
		})
	}
}

// A script Ansible cannot start is a failure that names the stack and how to
// read its logs, whichever of the role's steps needed the script.
func TestComposeStackFailedApplySurvivesMissingScript(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "made up's stack")
	writeComposeProject(t, projectDir)
	bin := writeFakeDocker(t, nil)
	scripts, err := os.ReadDir(composeStackRolePath(t, "files"))
	if err != nil {
		t.Fatal(err)
	}
	var omit []string
	for _, script := range scripts {
		omit = append(omit, script.Name())
	}
	output, failed := runComposeStackTasks(t, composeStackInstallTasks(t, "Apply compose stack"), composeStackVars(projectDir), bin, omit...)
	for _, want := range []string{
		"compose_stack[made-up-stack]: docker compose up did not report a result",
		"Container status could not be read", "--tail 200",
	} {
		if !failed || !strings.Contains(output, want) {
			t.Errorf("failed = %v, want a failure that says %q", failed, want)
		}
	}
	if !printedCommandRunsAs(t, output, bin, []string{"compose", "--project-directory", projectDir, "logs", "--no-color", "--tail", "200"}) {
		t.Error("the fallback log command does not run as printed")
	}
}

const (
	causeUnknown  = "unknown cause"
	causeSeveral  = "more than one known cause was reported"
	causePort     = "a published port is already in use on the host"
	causeImage    = "a required image is missing on the host"
	causeDocker   = "Docker is not running or cannot be reached"
	causeMount    = "a volume or bind mount failed"
	causeNetwork  = "a required Docker network does not exist"
	causeConflict = "another container already uses a container name"
	causeHealth   = "a container or a dependency is unhealthy or failed"
	causeTimeout  = "the containers were not ready within the wait timeout"
	causeConfig   = "Docker Compose cannot read its configuration"
)

// composeFailures holds error output Docker and Compose print, with made-up
// private text in every part they fill in.
var composeFailures = map[string]struct{ output, cause string }{
	"port, engine":               {`Error response from daemon: driver failed programming external connectivity on endpoint made-up-private (made-up-private): Bind for 127.0.0.1:49317 failed: port is already allocated`, causePort},
	"port, host listener":        {`Error response from daemon: driver failed programming external connectivity on endpoint made-up-private: failed to bind host port for 127.0.0.1:49317:172.18.0.2:80/tcp: address already in use`, causePort},
	"port, bind":                 {`Error response from daemon: ports are not available: exposing port TCP 127.0.0.1:49317 -> 127.0.0.1:0: listen tcp4 127.0.0.1:49317: bind: address already in use`, causePort},
	"image":                      {`Error response from daemon: No such image: made-up.invalid/made-up-private:1`, causeImage},
	"docker stopped":             {`Cannot connect to the Docker daemon at unix:///made-up-private.sock. Is the docker daemon running?`, causeDocker},
	"docker stopped, image":      {`unable to get image 'made-up-private': Cannot connect to the Docker daemon at unix:///made-up-private.sock. Is the docker daemon running?`, causeDocker},
	"mount source":               {`Error response from daemon: invalid mount config for type "bind": bind source path does not exist: /made-up-private`, causeMount},
	"mount type":                 {`Error response from daemon: failed to create task for container: failed to create shim task: OCI runtime create failed: error mounting "/made-up-private" to rootfs at "/tmp": not a directory: unknown`, causeMount},
	"external network":           {`network made-up-private declared as external, but could not be found`, causeNetwork},
	"network":                    {`Error response from daemon: failed to set up container networking: network made-up-private not found`, causeNetwork},
	"conflict":                   {`Error response from daemon: Conflict. The container name "/made-up-private" is already in use by container "made-up-private". You have to remove (or rename) that container to be able to reuse that name.`, causeConflict},
	"unhealthy":                  {`container made-up-private is unhealthy`, causeHealth},
	"dependency unhealthy":       {`dependency failed to start: container made-up-private is unhealthy`, causeHealth},
	"dependency failed":          {`service "made-up-private" didn't complete successfully: exit 3`, causeHealth},
	"timeout":                    {`application not healthy after 5s`, causeTimeout},
	"unknown":                    {`Error response from daemon: made-up-private`, causeUnknown},
	"known words, unknown form":  {`made-up-private: port is already allocated, No such image, is unhealthy, application not healthy after 5s`, causeUnknown},
	"two causes":                 {"container made-up-private is unhealthy\napplication not healthy after 5s", causeSeveral},
	"two causes in one message":  {`Error response from daemon: error mounting "/made-up-private: listen tcp x: bind: address already in use" to rootfs at "/tmp"`, causeSeveral},
	"same cause twice":           {"container made-up-private-a is unhealthy\ncontainer made-up-private-b is unhealthy", causeHealth},
	"progress line, then reason": {" Container made-up-private  Error response from daemon: No such image: made-up-private\nError response from daemon: No such image: made-up-private", causeImage},
}

// The error still says why an apply failed, in fixed words: known Docker and
// Compose messages select them, and nothing from a message is printed. When
// messages do not agree on one cause, none is named.
func TestComposeStackFailedApplyNamesKnownCauses(t *testing.T) {
	for name, tc := range composeFailures {
		t.Run(name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			output, _, _ := failedApply(t, projectDir, map[string]string{"rows": "",
				"up-output": "made-up-private-before\n" + tc.output + "\nmade-up-private-after\n"})
			assertNoPrivateOutput(t, output)
			if want := "docker compose up failed with exit status 14: " + tc.cause + "\n"; !strings.Contains(output, want) {
				t.Errorf("Ansible output missing %q", want)
			}
		})
	}

	// A project Compose cannot read is recognized by asking Compose, whatever
	// the failed command printed.
	projectDir := filepath.Join(t.TempDir(), "stack")
	output, _, _ := failedApply(t, projectDir, map[string]string{"rows": "", "config-status": "15",
		"up-output": "failed to read .env: line 1: unterminated quoted value \"made-up-private\napplication not healthy after 5s\n"})
	assertNoPrivateOutput(t, output)
	for _, want := range []string{"docker compose up failed with exit status 14: " + causeConfig, "config --quiet"} {
		if !strings.Contains(output, want) {
			t.Errorf("Ansible output missing %q", want)
		}
	}
}

// Every Compose step of the role, and Listmonk's restart, reports its result
// without any text from Docker, Compose or a container.
func TestComposeStackStepsHideComposeOutput(t *testing.T) {
	health := "container made-up-private is unhealthy\n"
	steps := map[string]func(t *testing.T) []map[string]any{
		"restart": func(t *testing.T) []map[string]any { return composeStackTaskFile(t, "restart.yml") },
		"stop":    func(t *testing.T) []map[string]any { return composeStackTaskFile(t, "stop.yml") },
		"apply": func(t *testing.T) []map[string]any {
			return composeStackInstallTasks(t, "Apply compose stack")
		},
		"status": func(t *testing.T) []map[string]any {
			return slices.DeleteFunc(composeStackTaskFile(t, "validate.yml"), func(task map[string]any) bool {
				name, _ := task["name"].(string)
				return strings.Contains(name, "HTTP health")
			})
		},
	}
	for _, tc := range []struct {
		name, step         string
		files              map[string]string
		wantFailed         bool
		wantChanged        bool
		want               string
		wantCall, dontCall string
	}{
		{name: "restarted", step: "restart", files: map[string]string{"restart-changes": ""}, wantChanged: true, wantCall: " restart"},
		{name: "restart without containers", step: "restart", wantCall: " restart"},
		{name: "restart fails", step: "restart", files: map[string]string{"restart-status": "3", "restart-output": health},
			wantFailed: true, want: "docker compose restart failed with exit status 3: " + causeHealth},
		{name: "stopped", step: "stop", files: map[string]string{"stop-changes": ""}, wantChanged: true, wantCall: " stop"},
		{name: "stop cannot create containers", step: "stop", files: map[string]string{"up-status": "4", "up-output": "Error response from daemon: No such image: made-up-private\n"},
			wantFailed: true, want: "docker compose stop failed with exit status 4: " + causeImage, dontCall: " stop"},
		{name: "stop fails", step: "stop", files: map[string]string{"stop-status": "5"},
			wantFailed: true, want: "docker compose stop failed with exit status 5: " + causeUnknown},
		{name: "apply changed a container", step: "apply", files: map[string]string{"up-changes": ""}, wantChanged: true},
		{name: "apply changed nothing", step: "apply"},
		{name: "running", step: "status"},
		{name: "no status", step: "status", files: map[string]string{"ps-fails": ""}, wantFailed: true, want: "docker compose ps failed with exit status 1: " + causeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			files := map[string]string{"rows": "/made-up-web|running|none|0|false|0|web\n"}
			for name, content := range tc.files {
				files[name] = content
			}
			bin := writeFakeDocker(t, files)
			output, failed := runComposeStackTasks(t, steps[tc.step](t), composeStackVars(projectDir), bin)
			assertNoPrivateOutput(t, output)
			if failed != tc.wantFailed || playChanged(output) != tc.wantChanged {
				t.Errorf("failed = %v, changed = %v, want %v and %v", failed, playChanged(output), tc.wantFailed, tc.wantChanged)
			}
			if !strings.Contains(output, tc.want) {
				t.Errorf("Ansible output missing %q", tc.want)
			}
			calls := fakeDockerCalls(t, bin)
			if !strings.Contains(calls, tc.wantCall) || (tc.dontCall != "" && strings.Contains(calls, tc.dontCall)) {
				t.Errorf("docker calls must have %q and not %q:\n%s", tc.wantCall, tc.dontCall, calls)
			}
		})
	}
}

func TestListmonkRestartHidesComposeOutput(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files       map[string]string
		wantFailed  bool
		wantChanged bool
		want        string
	}{
		{"restarted", map[string]string{"restart-changes": ""}, false, true, ""},
		{"fails", map[string]string{"restart-status": "3", "restart-output": "container made-up-private is unhealthy\n"},
			true, true, "docker compose restart failed with exit status 3: " + causeHealth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireAnsiblePlaybook(t)
			requirePinnedCollections(t, repoAnsibleDir(t))
			dir := t.TempDir()
			projectDir := filepath.Join(dir, "stack")
			writeComposeProject(t, projectDir)
			roles := filepath.Dir(composeStackRolePath(t))
			if err := os.MkdirAll(filepath.Join(dir, "roles", "listmonk", "tasks"), 0o700); err != nil {
				t.Fatal(err)
			}
			for link, target := range map[string]string{
				filepath.Join("listmonk", "handlers"): filepath.Join(roles, "listmonk", "handlers"),
				"compose_stack":                       filepath.Join(roles, "compose_stack"),
			} {
				if err := os.Symlink(target, filepath.Join(dir, "roles", link)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "roles", "listmonk", "tasks", "main.yml"), []byte(
				"- name: Change a setting\n  ansible.builtin.command: \"true\"\n  changed_when: true\n  notify: Listmonk | restart via compose_stack\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.files["rows"] = "/made-up-web|running|none|0|false|0|web\n"
			bin := writeFakeDocker(t, tc.files)
			output, failed := runPlay(t, dir, "listmonk", map[string]any{"listmonk_project_dir": projectDir}, bin)
			assertNoPrivateOutput(t, output)
			if failed != tc.wantFailed || playChanged(output) != tc.wantChanged || !strings.Contains(output, tc.want) {
				t.Errorf("failed = %v, changed = %v, want %v, %v and %q", failed, playChanged(output), tc.wantFailed, tc.wantChanged, tc.want)
			}
			if !strings.Contains(fakeDockerCalls(t, bin), " restart") {
				t.Error("the handler did not restart the stack")
			}
		})
	}
}

// pullTasks are the role's real pull and pull failure tasks.
func pullTasks(t *testing.T) []map[string]any {
	t.Helper()
	return composeStackInstallTasks(t, "Pull compose stack images", "Fail when compose stack images cannot be pulled")
}

// A pull failure still says whether DNS, the registry or the image is the
// problem, in fixed words.
func TestComposeStackPullNamesKnownCauses(t *testing.T) {
	const (
		dns     = "the registry's name could not be resolved (DNS)"
		connect = "the registry could not be reached"
		access  = "the registry refused access"
		missing = "the image or tag does not exist"
		either  = "the image does not exist or the registry refused access"
	)
	for name, tc := range map[string]struct{ output, cause string }{
		"dns timeout":         {`Error response from daemon: Get "https://made-up-private/v2/": dial tcp: lookup made-up-private on 127.0.0.53:53: i/o timeout`, dns},
		"dns no host":         {`failed to do request: Head "https://made-up-private": dial tcp: lookup made-up-private: no such host`, dns},
		"connection refused":  {`Error response from daemon: Get "https://made-up-private/v2/": dial tcp 192.0.2.1:443: connect: connection refused`, connect},
		"connection timeout":  {`Error response from daemon: Get "https://made-up-private/v2/": dial tcp 192.0.2.1:443: i/o timeout`, connect},
		"no route":            {`Error response from daemon: Get "https://made-up-private/v2/": dial tcp [2001:db8::1]:443: connect: network is unreachable`, connect},
		"tls handshake":       {`Error response from daemon: Get "https://made-up-private/v2/": net/http: TLS handshake timeout`, connect},
		"certificate":         {`Error response from daemon: Get "https://made-up-private/v2/": tls: failed to verify certificate: x509: certificate signed by unknown authority`, "the registry's TLS certificate is not trusted"},
		"login":               {`Error response from daemon: Head "https://made-up-private": unauthorized: authentication required`, access},
		"denied":              {`Error response from daemon: error from registry: denied`, access},
		"denied or missing":   {`Error response from daemon: pull access denied for made-up-private, repository does not exist or may require 'docker login': denied: requested access to the resource is denied`, either},
		"tag":                 {`Error response from daemon: manifest for made-up-private not found: manifest unknown: manifest unknown`, missing},
		"reference":           {`failed to resolve reference "made-up-private": made-up-private: not found`, missing},
		"platform":            {`no matching manifest for linux/made-up-private in the manifest list entries`, "the image has no version for this host's CPU"},
		"rate":                {`Error response from daemon: toomanyrequests: made-up-private`, "the registry's rate limit was reached"},
		"disk":                {`failed to register layer: write /made-up-private: no space left on device`, "the host's disk is full"},
		"docker":              {`Cannot connect to the Docker daemon at unix:///made-up-private.sock. Is the docker daemon running?`, causeDocker},
		"unknown":             {`Error response from daemon: made-up-private`, causeUnknown},
		"dns, then refused":   {"dial tcp: lookup made-up-private: no such host\ndial tcp 192.0.2.1:443: connect: connection refused", causeSeveral},
		"mixed in one":        {`failed to resolve reference "made-up-private toomanyrequests: ": made-up-private: not found`, causeSeveral},
		"progress and reason": {" made-up-private Error dial tcp: lookup made-up-private: no such host\ndial tcp: lookup made-up-private: no such host", dns},
	} {
		t.Run(name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			bin := writeFakeDocker(t, map[string]string{"pull-status": "18",
				"pull-output": "made-up-private-before\n" + tc.output + "\nmade-up-private-after\n"})
			output, failed := runComposeStackTasks(t, pullTasks(t), composeStackVars(projectDir), bin)
			assertNoPrivateOutput(t, output)
			if want := "compose_stack[made-up-stack] pull failed: " + tc.cause; !failed || !strings.Contains(output, want) {
				t.Errorf("failed = %v, want a failure that says %q", failed, want)
			}
		})
	}
}

// Compose's parse errors quote the line they stop at, which can hold a value.
// Compose stops there before it contacts Docker or a registry.
func TestComposeStackHidesConfigurationErrors(t *testing.T) {
	requireDockerCompose(t)
	// The role falls back to docker ps when Compose cannot parse the project.
	// Keep the real Compose parser but never query the developer's daemon.
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "docker.sock"))
	for step, tasks := range map[string][]map[string]any{
		"pull":         pullTasks(t),
		"apply":        composeStackInstallTasks(t, "Apply compose stack"),
		"status check": composeStackTaskFile(t, "validate.yml"),
		"image prune":  composeStackInstallTasks(t, "Remove superseded compose stack images", "Report superseded image removal failure"),
	} {
		for problem, content := range map[string]string{
			"unclosed quote": "MADE_UP_SETTING=\"made-up-private-value\n",
			"invalid name":   "MADE UP/SETTING=made-up-private-value\n",
		} {
			t.Run(step+" "+problem, func(t *testing.T) {
				projectDir := t.TempDir()
				for name, text := range map[string]string{
					".env":               content,
					"docker-compose.yml": "name: fw-made-up-unreadable\nservices:\n  probe:\n    image: made-up.invalid/probe:1\n    network_mode: none\n    env_file: [.env]\n",
				} {
					if err := os.WriteFile(filepath.Join(projectDir, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				output, failed := runComposeStackTasks(t, tasks, composeStackVars(projectDir), "")
				assertNoPrivateOutput(t, output)
				if step == "image prune" {
					// Pruning never fails the play; its message stays fixed.
					if want := "could not list its images for pruning"; failed || !strings.Contains(output, want) {
						t.Errorf("failed = %v, want a message that says %q", failed, want)
					}
					return
				}
				for _, want := range []string{causeConfig, "config --quiet"} {
					if !failed || !strings.Contains(output, want) {
						t.Errorf("failed = %v, want a failure that says %q", failed, want)
					}
				}
			})
		}
	}
}

// docker_compose_v2 accepts only "all" and "local" for remove_images, so the
// role's cleanup task stops at its arguments and never runs Compose, which
// failed_when: false hides. No real Docker is reachable from this test.
func TestComposeStackCleanupNeverReachesCompose(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "stack")
	writeComposeProject(t, projectDir)
	bin := writeFakeDocker(t, nil)
	output, failed := runComposeStackTasks(t, composeStackTaskFile(t, "cleanup.yml"), composeStackVars(projectDir), bin)
	if failed {
		t.Errorf("cleanup failed:\n%s", output)
	}
	if !strings.Contains(output, "value of remove_images must be one of") {
		t.Errorf("the module accepted remove_images:\n%s", output)
	}
	if calls := fakeDockerCalls(t, bin); calls != "" {
		t.Errorf("cleanup called docker:\n%s", calls)
	}
}

// composeScript runs the role's Compose script against fakeDocker.
func composeScript(t *testing.T, bin string, env []string, args ...string) (stdout string, exitCode int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{composeStackRolePath(t, "files", "compose-stack.sh")}, args...)...)
	cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.Stdin = strings.NewReader("y\n")
	out, _ := cmd.Output()
	if stderr.Len() > 0 {
		t.Errorf("the script wrote to stderr: %q", stderr.String())
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// The script keeps the options the Compose module ran with, uses the Docker
// server the module used, whatever the current Docker context, and reports a
// change whenever containers changed or could not be compared.
func TestComposeScriptOptionsAndChanges(t *testing.T) {
	const rows = "/made-up-web|running|none|0|false|0|web\n"
	const defaultHost = "unix:///var/run/docker.sock"
	for _, tc := range []struct {
		name    string
		args    []string
		env     []string
		files   map[string]string
		wantOut string
		wantUp  string
	}{
		{"nothing changed", []string{"auto", "true", "300"}, nil, map[string]string{"rows": rows}, "",
			"--host " + defaultHost + " compose --ansi never --project-directory DIR up --detach --no-color --quiet-pull --pull never --wait --wait-timeout 300 --"},
		{"containers replaced", []string{"always", "true", "60"}, nil, map[string]string{"rows": rows, "up-changes": ""}, "changed\n",
			"--host " + defaultHost + " compose --ansi never --project-directory DIR up --detach --no-color --quiet-pull --pull never --force-recreate --wait --wait-timeout 60 --"},
		{"containers kept", []string{"never", "false", "60"}, []string{"DOCKER_HOST=tcp://made-up:1"}, map[string]string{"rows": rows}, "",
			"--host tcp://made-up:1 compose --ansi never --project-directory DIR up --detach --no-color --quiet-pull --pull never --no-recreate --"},
		{"tls", []string{"auto", "false", "60"}, []string{"DOCKER_TLS=Yes"}, map[string]string{"rows": rows}, "",
			"--host " + defaultHost + " --tls compose --ansi never --project-directory DIR up --detach --no-color --quiet-pull --pull never --"},
		{"verified tls wins over tls", []string{"auto", "false", "60"}, []string{"DOCKER_TLS=1", "DOCKER_TLS_VERIFY=1", "DOCKER_CONTEXT=made-up"}, map[string]string{"rows": rows}, "",
			"--host " + defaultHost + " --tlsverify compose --ansi never --project-directory DIR up --detach --no-color --quiet-pull --pull never --"},
		{"Compose reports a new network", []string{"auto", "false", "60"}, nil, map[string]string{"rows": rows, "up-output": " Network made-up-private  Creating\n"}, "changed\n", ""},
		{"containers cannot be listed", []string{"auto", "false", "60"}, nil, map[string]string{"rows": rows, "ps-fails": ""}, "changed\n", ""},
		{"containers cannot be inspected", []string{"auto", "false", "60"}, nil, map[string]string{"rows": rows, "inspect-fails": ""}, "changed\n", ""},
		{"no containers after a successful apply", []string{"auto", "false", "60"}, nil, map[string]string{"rows": ""}, "changed\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			bin := writeFakeDocker(t, tc.files)
			out, exitCode := composeScript(t, bin, tc.env, append([]string{"up", projectDir + "/"}, tc.args...)...)
			if out != tc.wantOut || exitCode != 0 {
				t.Errorf("output = %q, exit status %d, want %q and 0", out, exitCode, tc.wantOut)
			}
			calls := fakeDockerCalls(t, bin)
			if want := strings.ReplaceAll(tc.wantUp, "DIR", projectDir); !slices.Contains(strings.Split(calls, "\n"), want) && want != "" {
				t.Errorf("docker calls miss %q:\n%s", want, calls)
			}
			for _, call := range strings.Split(strings.TrimSpace(calls), "\n") {
				if !strings.HasPrefix(call, "--host ") {
					t.Errorf("a docker call uses the current Docker context: %q", call)
				}
			}
		})
	}

	projectDir := t.TempDir()
	for exit, args := range map[int][]string{
		2: {"up", projectDir, "made-up-private", "true", "5"},
		1: {"up", filepath.Join(projectDir, "made-up-missing"), "auto", "true", "5"},
	} {
		bin := writeFakeDocker(t, nil)
		out, exitCode := composeScript(t, bin, nil, args...)
		if exitCode != exit || strings.Contains(out, "made-up-private") || fakeDockerCalls(t, bin) != "" {
			t.Errorf("%q: exit status %s, output %q, want status %d and no docker call", args, strconv.Itoa(exitCode), out, exit)
		}
	}
}

const (
	notReady         = "docker compose up reported success, but "
	readyStarting    = notReady + "a container was still starting at the wait limit"
	readyNotRunning  = notReady + "a container was not running at the wait limit"
	readyUnhealthy   = notReady + "a container is unhealthy"
	readyFailed      = notReady + "a container stopped with an error or is in an unknown state"
	readyUnreadable  = notReady + "the state of its containers could not be read"
	readySeveral     = notReady + "more than one readiness problem was found"
	healthyContainer = "False|running|healthy|0|web\n"
)

// Compose can exit 0 from `up --wait` while a container with a health check is
// not healthy. The update then fails with the containers' status, reports the
// change it made and removes no images.
func TestComposeStackApplyFailsWhenContainersAreNotReady(t *testing.T) {
	for name, tc := range map[string]struct{ state, health, want string }{
		"starting":  {"running", "starting", readyStarting},
		"unhealthy": {"running", "unhealthy", readyUnhealthy},
	} {
		t.Run(name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			bin := writeFakeDocker(t, map[string]string{
				"up-changes": "",
				"rows":       "/made-up-web|" + tc.state + "|" + tc.health + "|0|false|0|web\n",
				"ready":      "False|" + tc.state + "|" + tc.health + "|0|web\n" + healthyContainer + healthyContainer,
			})
			vars := composeStackVars(projectDir)
			vars["compose_stack_wait_timeout"] = 1
			output, failed := runComposeStackTasks(t,
				composeStackInstallTasks(t, "Apply compose stack", "Remove superseded compose stack images"), vars, bin)
			assertNoPrivateOutput(t, output)
			if !failed {
				t.Error("the update succeeded")
			}
			for _, want := range []string{
				"changed\n" + tc.want,
				"compose_stack[made-up-stack]: " + tc.want + "\n",
				"service=web container=made-up-web state=running health=" + tc.health + " ",
				"logs --no-color --tail 200 web",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("Ansible output missing %q", want)
				}
			}
			if calls := fakeDockerCalls(t, bin); strings.Contains(calls, "config --images") || strings.Contains(calls, " logs ") {
				t.Errorf("image removal or log collection ran after the failed update; docker calls:\n%s", calls)
			}
		})
	}
}

// fakeDate prints each line of "clock" in turn and then repeats the last, or
// the time in "now". fakeSleep moves "now" forward.
const (
	fakeDate = `#!/bin/sh
here=$(dirname "$0")
if [ ! -e "$here/clock" ]; then cat "$here/now"; exit 0; fi
echo call >> "$here/date-calls"
value=$(sed -n "$(wc -l < "$here/date-calls" | tr -d ' ')p" "$here/clock")
echo "${value:-$(tail -n 1 "$here/clock")}"
`
	fakeSleep = `#!/bin/sh
here=$(dirname "$0")
echo "$1" >> "$here/sleeps"
echo $(($(cat "$here/now") + $1)) > "$here/now"
`
)

// After a successful `up --wait` the script checks the containers Compose
// manages for the current services. It retries only states that can still
// become ready, and never starts another check after the wait limit, which
// counts from before `up`; only the first check may come after it.
func TestComposeScriptChecksReadinessAfterUp(t *testing.T) {
	one := func(row string) string { return row + "\n" + healthyContainer + healthyContainer }
	for _, tc := range []struct {
		name  string
		files map[string]string
		limit string
		want  string // empty when the update succeeds
		reads int
	}{
		{name: "healthy", reads: 1},
		{name: "no health check", files: map[string]string{"ready": one("False|running|none|0|web")}, reads: 1},
		{name: "starting", files: map[string]string{"ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 5},
		{name: "starting, then healthy", files: map[string]string{"ready-1": one("False|running|starting|0|web"), "ready-2": one("False|running|starting|0|web")}, reads: 3},
		{name: "unhealthy replica", files: map[string]string{"ready": one("False|running|unhealthy|0|web")}, want: readyUnhealthy, reads: 1},
		{name: "starting, then unhealthy", files: map[string]string{"ready-1": one("False|running|starting|0|web"), "ready": one("False|running|unhealthy|0|web")}, want: readyUnhealthy, reads: 2},
		{name: "unknown health", files: map[string]string{"ready": one("False|running|made-up-private|0|web")}, want: readyFailed, reads: 1},
		{name: "created", files: map[string]string{"ready": one("False|created|none|0|web")}, want: readyNotRunning, reads: 5},
		{name: "restarting", files: map[string]string{"ready": one("False|restarting|unhealthy|1|web")}, want: readyNotRunning, reads: 5},
		{name: "paused", files: map[string]string{"ready": one("False|paused|healthy|0|web")}, want: readyNotRunning, reads: 5},
		{name: "removing", files: map[string]string{"ready": one("False|removing|none|0|web")}, want: readyNotRunning, reads: 5},
		{name: "removing, then replaced", files: map[string]string{"ready-1": one("False|removing|none|0|web")}, reads: 2},
		{name: "exited 0", files: map[string]string{"ready": one("False|exited|none|0|web")}, reads: 1},
		{name: "exited 0 with a health check", files: map[string]string{"ready": one("False|exited|unhealthy|0|web")}, reads: 1},
		{name: "exited with an error", files: map[string]string{"ready": one("False|exited|none|3|web")}, want: readyFailed, reads: 1},
		{name: "dead", files: map[string]string{"ready": one("False|dead|none|0|web")}, want: readyFailed, reads: 1},
		{name: "unknown state", files: map[string]string{"ready": one("False|made-up-private|none|0|web")}, want: readyFailed, reads: 1},
		{name: "paused, then exited with an error", files: map[string]string{"ready-1": one("False|paused|none|0|web"), "ready": one("False|exited|none|1|web")}, want: readyFailed, reads: 2},
		{name: "two problems", files: map[string]string{"ready": "False|running|unhealthy|0|web\nFalse|exited|none|1|web\n" + healthyContainer}, want: readySeveral, reads: 1},
		{name: "two unready states at the limit", files: map[string]string{"ready": "False|running|starting|0|web\nFalse|created|none|0|web\n" + healthyContainer}, want: readySeveral, reads: 5},
		{name: "two containers with one problem", files: map[string]string{"ready": "False|dead|none|1|web\nFalse|exited|none|1|web\n" + healthyContainer}, want: readyFailed, reads: 1},

		{name: "no containers", files: map[string]string{"ids": ""}, reads: 0},
		{name: "removed service", files: map[string]string{"ready": one("False|exited|none|1|old-web")}, reads: 1},
		{name: "service name that is a pattern", files: map[string]string{"ready": one("False|exited|none|1|*")}, reads: 1},
		{name: "one-off container", files: map[string]string{"ready": one("True|exited|none|1|web")}, reads: 1},
		{name: "service of an active profile", files: map[string]string{"services": "batch\nweb\n", "ready": one("False|running|unhealthy|0|batch")}, want: readyUnhealthy, reads: 1},
		{name: "service of an inactive profile", files: map[string]string{"ready": one("False|running|unhealthy|0|batch")}, reads: 1},
		{name: "no services", files: map[string]string{"services": "", "ready": one("False|exited|none|1|web")}, reads: 1},

		{name: "services cannot be read", files: map[string]string{"services-fails": ""}, want: readyUnreadable, reads: 0},
		{name: "containers cannot be listed", files: map[string]string{"ps-fails-after-up": ""}, want: readyUnreadable, reads: 0},
		{name: "container gone between list and read", files: map[string]string{"ready-fails-1": ""}, reads: 2},
		{name: "reads fail apart", files: map[string]string{"ready-fails-1": "", "ready-2": one("False|running|starting|0|web"), "ready-fails-3": ""}, reads: 4},
		{name: "reads keep failing", files: map[string]string{"ready-fails": ""}, want: readyUnreadable, reads: 2},
		{name: "a container is missing from the reads", files: map[string]string{"ready": healthyContainer}, want: readyUnreadable, reads: 2},
		{name: "no service label", files: map[string]string{"ready": one("False|running|healthy|0|")}, want: readyUnreadable, reads: 2},
		{name: "no one-off label", files: map[string]string{"ready": one("<no value>|running|healthy|0|web")}, want: readyUnreadable, reads: 2},
		{name: "read fails with no time left", files: map[string]string{"ready-fails-1": ""}, limit: "0", want: readyUnreadable, reads: 1},

		{name: "limit 0, healthy", limit: "0", reads: 1},
		{name: "limit 0, starting", files: map[string]string{"ready": one("False|running|starting|0|web")}, limit: "0", want: readyStarting, reads: 1},
		{name: "limit 1, starting", files: map[string]string{"ready": one("False|running|starting|0|web")}, limit: "1", want: readyStarting, reads: 1},
		{name: "up used some time", files: map[string]string{"up-takes": "3", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 2},
		{name: "up used all time, starting", files: map[string]string{"up-takes": "5", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},
		{name: "up used more time, healthy", files: map[string]string{"up-takes": "600"}, reads: 1},
		{name: "a sleep passed the limit", files: map[string]string{"clock": "1000\n1003\n1010\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},

		{name: "clock stands still", files: map[string]string{"clock": "1000\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 5},
		{name: "clock set back during up", files: map[string]string{"clock": "1000\n900\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},
		{name: "clock set back while checking", files: map[string]string{"clock": "1000\n1001\n990\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},
		{name: "clock set forward", files: map[string]string{"clock": "1000\n9000\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},
		{name: "no clock", files: map[string]string{"clock": "made-up-private\n", "ready": one("False|running|starting|0|web")}, want: readyStarting, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"now": "1000\n", "ids": "id-1\nid-2\nid-3\n", "up-changes": ""}
			for name, content := range tc.files {
				files[name] = content
			}
			limit := tc.limit
			if limit == "" {
				limit = "5"
			}
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			bin := writeFakeDocker(t, files)
			writeFakeClock(t, bin)
			out, exitCode := composeScript(t, bin, nil, "up", projectDir, "auto", "true", limit)
			want, wantCode := "changed\n", 0
			if tc.want != "" {
				want, wantCode = want+tc.want+"\n", 1
			}
			if out != want || exitCode != wantCode {
				t.Errorf("output = %q, exit status %d, want %q and %d", out, exitCode, want, wantCode)
			}
			reads, _ := os.ReadFile(filepath.Join(bin, "ready-reads"))
			if got := strings.Count(string(reads), "\n"); got != tc.reads {
				t.Errorf("the container states were read %d times, want %d", got, tc.reads)
			}
			if tc.reads > 0 && len(tc.files) == 0 {
				assertReadyFormatReadsFixedFields(t, bin)
			}
		})
	}

	// Without waiting, or when Compose fails, the states are not read.
	for name, tc := range map[string]struct {
		wait, status, want string
		code               int
	}{
		"not waiting":   {"false", "0", "", 0},
		"Compose fails": {"true", "7", "docker compose up failed with exit status 7: " + causeUnknown + "\n", 7},
	} {
		t.Run(name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), "stack")
			writeComposeProject(t, projectDir)
			bin := writeFakeDocker(t, map[string]string{"now": "1000\n", "ids": "id-1\n", "up-status": tc.status, "ready": "False|running|unhealthy|0|web\n"})
			writeFakeClock(t, bin)
			out, exitCode := composeScript(t, bin, nil, "up", projectDir, "auto", tc.wait, "5")
			if out != tc.want || exitCode != tc.code {
				t.Errorf("output = %q, exit status %d, want %q and %d", out, exitCode, tc.want, tc.code)
			}
			if _, err := os.Stat(filepath.Join(bin, "ready-reads")); err == nil {
				t.Error("the container states were read")
			}
		})
	}
}

func writeFakeClock(t *testing.T, bin string) {
	t.Helper()
	for name, content := range map[string]string{"date": fakeDate, "sleep": fakeSleep} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// assertReadyFormatReadsFixedFields runs the readiness check's inspect format
// against containers in Docker's shape.
func assertReadyFormatReadsFixedFields(t *testing.T, bin string) {
	t.Helper()
	format, err := os.ReadFile(filepath.Join(bin, "ready-format"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := template.New("ready").Parse(string(format))
	if err != nil {
		t.Fatalf("parse inspect format: %v", err)
	}
	labels := func(oneOff string) map[string]any {
		return map[string]any{
			"Labels": map[string]string{"com.docker.compose.service": "web", "com.docker.compose.oneoff": oneOff, "other": "made-up-private"},
			"Env":    []string{"made-up-private"}, "Cmd": []string{"made-up-private"},
		}
	}
	for want, container := range map[string]map[string]any{
		"False|running|healthy|0|web": {"Config": labels("False"), "State": map[string]any{
			"Status": "running", "ExitCode": 0, "Error": "made-up-private", "Health": map[string]any{"Status": "healthy", "Log": "made-up-private"}}},
		"True|exited|none|3|web": {"Config": labels("True"), "State": map[string]any{"Status": "exited", "ExitCode": 3, "Health": nil}},
	} {
		var got strings.Builder
		if err = tmpl.Execute(&got, container); err != nil {
			t.Fatalf("run inspect format: %v", err)
		}
		if got.String() != want {
			t.Errorf("inspect format gives %q, want %q", got.String(), want)
		}
	}
}

// assertStatusFormatReadsFixedFields runs the recorded inspect format against
// containers in Docker's shape and requires the rows the fake docker returns.
func assertStatusFormatReadsFixedFields(t *testing.T, bin string) {
	t.Helper()
	format, err := os.ReadFile(filepath.Join(bin, "format"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := template.New("inspect").Parse(string(format))
	if err != nil {
		t.Fatalf("parse inspect format: %v", err)
	}
	type health struct {
		Status string
		Log    []string
	}
	type state struct {
		Status, Error string
		Health        *health
		ExitCode      int
		OOMKilled     bool
	}
	type config struct {
		Labels   map[string]string
		Env, Cmd []string
	}
	type container struct {
		Name         string
		RestartCount int
		State        *state
		Config       *config
	}
	for want, c := range map[string]container{
		"/made-up-web|running|unhealthy|0|false|0|web": {Name: "/made-up-web",
			State:  &state{Status: "running", Error: "made-up-private-error", Health: &health{Status: "unhealthy", Log: []string{"made-up-private-probe"}}},
			Config: &config{Labels: map[string]string{"com.docker.compose.service": "web", "other": "made-up-private-label"}, Env: []string{"made-up-private-env"}}},
		"/made-up-worker|exited|none|137|true|3|worker": {Name: "/made-up-worker", RestartCount: 3,
			State:  &state{Status: "exited", ExitCode: 137, OOMKilled: true},
			Config: &config{Labels: map[string]string{"com.docker.compose.service": "worker"}, Cmd: []string{"made-up-private-command"}}},
	} {
		var got strings.Builder
		if err = tmpl.Execute(&got, c); err != nil {
			t.Fatalf("run inspect format: %v", err)
		}
		if got.String() != want {
			t.Errorf("inspect format gives %q, want %q", got.String(), want)
		}
	}
}

// printedCommandRunsAs reports whether a log command printed in output passes
// docker exactly the given arguments, after any connection options, when a
// shell runs it.
func printedCommandRunsAs(t *testing.T, output, bin string, want []string) bool {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		at := strings.Index(line, "docker compose --project-directory ")
		if at < 0 || !strings.Contains(line, " logs ") {
			continue
		}
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", strings.TrimRight(line[at:], "\" ,"))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		if err := cmd.Run(); err != nil {
			continue
		}
		args, err := os.ReadFile(filepath.Join(bin, "last-args"))
		if err == nil && slices.Equal(strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"), want) {
			return true
		}
	}
	return false
}
