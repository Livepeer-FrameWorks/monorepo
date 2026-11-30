package provisioner

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testDockerHost = "unix:///var/run/docker.sock"

// composeTestImage returns the image for tests against a real Docker, which
// run only when FRAMEWORKS_COMPOSE_TEST_IMAGE names an image with sleep and sh
// that is already on this machine. Nothing is pulled.
func composeTestImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("FRAMEWORKS_COMPOSE_TEST_IMAGE")
	if image == "" {
		t.Skip("set FRAMEWORKS_COMPOSE_TEST_IMAGE to a local image to run against a real Docker")
	}
	requireDockerCompose(t)
	if err := exec.CommandContext(t.Context(), "docker", "--host", testDockerHost, "image", "inspect", "--format", "{{.Id}}", image).Run(); err != nil {
		t.Fatalf("image %s is not on this machine: %v", image, err)
	}
	return image
}

func testDocker(t *testing.T, args ...string) string {
	t.Helper()
	// Cleanup runs after the test's context ends.
	out, err := exec.Command("docker", append([]string{"--host", testDockerHost}, args...)...).Output() //nolint:noctx
	if err != nil {
		t.Errorf("docker %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

// liveProject is a uniquely named Compose project. Only containers and
// networks that carry its project name, and containers created from below its
// own directory, are removed, each by its ID.
type liveProject struct {
	name, root, dir string
}

func newLiveProject(t *testing.T) *liveProject {
	t.Helper()
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	p := &liveProject{name: "fw-compose-live-" + hex.EncodeToString(random), root: t.TempDir()}
	p.dir = filepath.Join(p.root, "stack")
	if err := os.Mkdir(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.remove(t) })
	return p
}

func (p *liveProject) containers(t *testing.T) []string {
	t.Helper()
	return strings.Fields(testDocker(t, "ps", "--all", "--quiet", "--no-trunc", "--filter", "label=com.docker.compose.project="+p.name))
}

func (p *liveProject) remove(t *testing.T) {
	for _, id := range p.containers(t) {
		identity := testDocker(t, "container", "inspect", "--format",
			`{{index .Config.Labels "com.docker.compose.project"}}|{{index .Config.Labels "com.docker.compose.project.working_dir"}}`, id)
		project, dir, _ := strings.Cut(identity, "|")
		if project != p.name || !strings.HasPrefix(dir, p.root+string(filepath.Separator)) {
			t.Errorf("container %s is not this test's; left alone", id)
			continue
		}
		testDocker(t, "container", "stop", "--time", "1", id)
		testDocker(t, "container", "rm", id)
	}
	for _, id := range strings.Fields(testDocker(t, "network", "ls", "--quiet", "--no-trunc", "--filter", "label=com.docker.compose.project="+p.name)) {
		if testDocker(t, "network", "inspect", "--format", `{{index .Labels "com.docker.compose.project"}}`, id) != p.name {
			t.Errorf("network %s is not this test's; left alone", id)
			continue
		}
		testDocker(t, "network", "rm", id)
	}
}

func (p *liveProject) write(t *testing.T, services string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, "docker-compose.yml"), []byte("name: "+p.name+"\n"+services), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p *liveProject) run(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{composeStackRolePath(t, "files", "compose-stack.sh")}, args...)...)
	cmd.Env = append(os.Environ(), append([]string{"DOCKER_HOST=" + testDockerHost}, env...)...)
	out, _ := cmd.CombinedOutput()
	if strings.Contains(string(out), "made-up-private") {
		t.Errorf("%s printed private text: %s", args[0], out)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func sleepService(image, setting string) string {
	return fmt.Sprintf("services:\n  web:\n    image: %s\n    network_mode: none\n    init: true\n    command: [sleep, \"300\"]\n    environment:\n      MADE_UP: %s\n", image, setting)
}

// Every result the role reports holds for containers Compose created, however
// the project directory is written.
func TestComposeScriptReportsRealContainerChanges(t *testing.T) {
	image := composeTestImage(t)
	for name, path := range map[string]func(t *testing.T, p *liveProject) string{
		"plain path":     func(_ *testing.T, p *liveProject) string { return p.dir },
		"trailing slash": func(_ *testing.T, p *liveProject) string { return p.dir + "/" },
		"symlink": func(t *testing.T, p *liveProject) string {
			link := filepath.Join(p.root, "link")
			if err := os.Symlink(p.dir, link); err != nil {
				t.Fatal(err)
			}
			return link
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newLiveProject(t)
			dir := path(t, p)
			up := []string{"up", dir, "auto", "true", "60"}
			step := func(what, want string, args ...string) {
				t.Helper()
				if out, code := p.run(t, nil, args...); out != want || code != 0 {
					t.Errorf("%s: output %q, exit status %d, want %q and 0", what, out, code, want)
				}
			}
			p.write(t, sleepService(image, "made-up-private-one"))
			step("create", "changed\n", up...)
			step("no change", "", up...)
			step("count", "running=1\n", "running", dir)
			if ids := p.containers(t); len(ids) == 1 {
				testDocker(t, "container", "stop", "--time", "1", ids[0])
			} else {
				t.Fatalf("the project has %d containers, want 1", len(ids))
			}
			step("start again", "changed\n", up...)
			p.write(t, sleepService(image, "made-up-private-two"))
			step("recreate", "changed\n", up...)
			step("restart", "changed\n", "restart", dir)
			status := func() string { out, _ := p.run(t, nil, "status", dir); return out }
			want := "service=web container=" + p.name + "-web-1 state=running health=none exit_code=0 oom_killed=false restarts=0\n"
			if out := status(); !strings.HasPrefix(out, want) {
				t.Errorf("status = %q, want it to start with %q", out, want)
			}
			// A project Compose cannot read is found by its directory label.
			if err := os.WriteFile(filepath.Join(p.dir, ".env"), []byte("X=\"made-up-private\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if out := status(); !strings.HasPrefix(out, want) {
				t.Errorf("status of an unreadable project = %q, want it to start with %q", out, want)
			}
			if out, code := p.run(t, nil, up...); code == 0 || !strings.Contains(out, "docker compose up failed with exit status ") || !strings.Contains(out, causeConfig) {
				t.Errorf("apply of an unreadable project: output %q, exit status %d", out, code)
			}
			if err := os.Remove(filepath.Join(p.dir, ".env")); err != nil {
				t.Fatal(err)
			}
			step("stop", "changed\n", "stop", dir)
			step("stop again", "", "stop", dir)
			step("count stopped", "running=0\n", "running", dir)
		})
	}
}

// The readiness check trusts `config --services` to name the services `up`
// starts, for profiles from the environment and from .env, with none active,
// and with dependencies. A service scaled to zero is listed and has no
// container.
func TestComposeConfigServicesNamesTheServicesUpStarts(t *testing.T) {
	image := composeTestImage(t)
	service := func(name, lines string) string {
		return "  " + name + ":\n    image: " + image + "\n    network_mode: none\n    init: true\n    command: [sleep, \"300\"]\n" + lines
	}
	services := "services:\n" +
		service("web", "    depends_on: [base]\n") +
		service("base", "") +
		service("batch", "    profiles: [jobs]\n    depends_on: [helper]\n") +
		service("helper", "    profiles: [jobs]\n") +
		service("idle", "    profiles: [other]\n") +
		service("zero", "    scale: 0\n")
	for name, tc := range map[string]struct {
		env     []string
		dotEnv  string
		started []string
	}{
		"no profile":               {nil, "", []string{"base", "web"}},
		"profile from .env":        {nil, "COMPOSE_PROFILES=jobs\n", []string{"base", "batch", "helper", "web"}},
		"profiles from env":        {[]string{"COMPOSE_PROFILES=jobs,other"}, "", []string{"base", "batch", "helper", "idle", "web"}},
		"env wins over .env":       {[]string{"COMPOSE_PROFILES=other"}, "COMPOSE_PROFILES=jobs\n", []string{"base", "idle", "web"}},
		"every profile from .env":  {nil, "COMPOSE_PROFILES=*\n", []string{"base", "batch", "helper", "idle", "web"}},
		"unknown profile from env": {[]string{"COMPOSE_PROFILES=made-up"}, "", []string{"base", "web"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newLiveProject(t)
			p.write(t, services)
			if tc.dotEnv != "" {
				if err := os.WriteFile(filepath.Join(p.dir, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if out, code := p.run(t, tc.env, "up", p.dir, "auto", "false", "5"); code != 0 {
				t.Fatalf("up: output %q, exit status %d", out, code)
			}
			var started []string
			for _, id := range p.containers(t) {
				started = append(started, testDocker(t, "container", "inspect", "--format", `{{index .Config.Labels "com.docker.compose.service"}}`, id))
			}
			slices.Sort(started)
			if !slices.Equal(started, tc.started) {
				t.Errorf("up started %q, want %q", started, tc.started)
			}
			cmd := exec.CommandContext(t.Context(), "docker", "--host", testDockerHost, "compose", "--ansi", "never", "--project-directory", p.dir, "config", "--services")
			cmd.Dir = p.dir
			cmd.Env = append(os.Environ(), tc.env...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("config --services: %v", err)
			}
			listed := strings.Fields(string(out))
			slices.Sort(listed)
			want := append(slices.Clone(tc.started), "zero")
			slices.Sort(want)
			if !slices.Equal(listed, want) {
				t.Errorf("config --services lists %q, want %q", listed, want)
			}
		})
	}
}

// With waiting on, projects that are ready succeed and those that are not fail,
// and only containers of the project's current services count.
func TestComposeScriptChecksRealReadiness(t *testing.T) {
	image := composeTestImage(t)
	service := func(name, command, lines string) string {
		return "  " + name + ":\n    image: " + image + "\n    pull_policy: never\n    network_mode: none\n    init: true\n    command: [sh, -c, \"" + command + "\"]\n" + lines
	}
	const (
		healthy = "    healthcheck: {test: [CMD, \"true\"], interval: 1s}\n"
		failing = "    healthcheck: {test: [CMD, \"false\"], interval: 1s, retries: 1}\n"
		after   = "    depends_on: {job: {condition: service_completed_successfully}}\n"
	)
	web := service("web", "sleep 300", healthy)
	for name, services := range map[string]string{
		"healthy":                          web,
		"healthy replicas":                 web + "    scale: 3\n",
		"no health check":                  service("web", "sleep 300", ""),
		"completed job":                    service("job", "exit 0", "") + web + after,
		"completed job, failing own check": service("job", "sleep 3", failing) + web + after,
	} {
		t.Run(name, func(t *testing.T) {
			p := newLiveProject(t)
			p.write(t, "services:\n"+services)
			if out, code := p.run(t, nil, "up", p.dir, "auto", "true", "30"); out != "changed\n" || code != 0 {
				t.Errorf("create: output %q, exit status %d, want changed and 0", out, code)
			}
		})
	}

	t.Run("unhealthy", func(t *testing.T) {
		p := newLiveProject(t)
		p.write(t, "services:\n"+service("web", "sleep 300", failing))
		out, code := p.run(t, nil, "up", p.dir, "auto", "true", "30")
		if code == 0 || !strings.HasPrefix(out, "changed\n") || !strings.HasSuffix(out, ": "+causeHealth+"\n") && !strings.HasSuffix(out, readyUnhealthy+"\n") {
			t.Errorf("output %q, exit status %d, want a failure that names an unhealthy container", out, code)
		}
	})

	// A failed container of a removed service, of `compose run` and of another
	// project does not fail an update of ready services.
	t.Run("unrelated containers", func(t *testing.T) {
		p, other := newLiveProject(t), newLiveProject(t)
		other.write(t, "services:\n"+service("web", "exit 3", ""))
		p.write(t, "services:\n"+web+service("old", "exit 3", ""))
		for _, project := range []*liveProject{other, p} {
			if out, code := project.run(t, nil, "up", project.dir, "auto", "false", "5"); code != 0 {
				t.Fatalf("up without waiting: output %q, exit status %d", out, code)
			}
		}
		oneOff := exec.CommandContext(t.Context(), "docker", "--host", testDockerHost, "compose", "--project-directory", p.dir,
			"run", "--no-TTY", "--no-deps", "web", "sh", "-c", "exit 3")
		if err := oneOff.Run(); oneOff.ProcessState == nil || oneOff.ProcessState.ExitCode() != 3 {
			t.Fatalf("compose run: %v, want exit status 3", err)
		}
		p.write(t, "services:\n"+web)
		if out, code := p.run(t, nil, "up", p.dir, "auto", "true", "30"); code != 0 {
			t.Errorf("output %q, exit status %d, want success", out, code)
		}
		failed := 0
		for _, id := range p.containers(t) {
			if testDocker(t, "container", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", id) == "exited 3" {
				failed++
			}
		}
		if failed != 2 {
			t.Errorf("the project has %d failed unrelated containers, want the removed service's and compose run's", failed)
		}
	})
}

// Real Docker and Compose messages select the fixed causes.
func TestComposeScriptNamesRealCauses(t *testing.T) {
	image := composeTestImage(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	service := func(name, lines string) string {
		return "  " + name + ":\n    image: " + image + "\n    init: true\n    command: [sleep, \"60\"]\n" + lines
	}
	const offline = "    network_mode: none\n"
	failing := "    healthcheck:\n      test: [CMD, \"false\"]\n      interval: 1s\n      retries: 1\n"
	for _, tc := range []struct {
		name, services, cause string
		env                   []string
		wait                  string
		started               bool
	}{
		{name: "port", cause: causePort, services: service("web", "    ports: [\""+listener.Addr().String()+":80\"]\n")},
		{name: "image", cause: causeImage, services: "  web:\n    image: made-up.invalid/made-up-private:1\n" + offline},
		{name: "docker", cause: causeDocker, services: service("web", offline), env: []string{"DOCKER_HOST=unix:///made-up-private.sock"}},
		{name: "mount source", cause: causeMount, services: service("web", offline+"    volumes: [{type: bind, source: ./made-up-private, target: /x, bind: {create_host_path: false}}]\n")},
		{name: "network", cause: causeNetwork, services: service("web", "    networks: [x]\n") + "networks:\n  x: {external: true, name: fw-made-up-private-missing}\n"},
		{name: "unhealthy", cause: causeHealth, services: service("web", offline+failing), wait: "30", started: true},
		{name: "dependency unhealthy", cause: causeHealth, started: true, wait: "30",
			services: service("base", offline+failing) + service("web", offline+"    depends_on: {base: {condition: service_healthy}}\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLiveProject(t)
			p.write(t, "services:\n"+tc.services)
			args := []string{"up", p.dir, "auto", "false", "5"}
			if tc.wait != "" {
				args = []string{"up", p.dir, "auto", "true", tc.wait}
			}
			out, code := p.run(t, tc.env, args...)
			if code == 0 || !strings.HasSuffix(out, fmt.Sprintf("docker compose up failed with exit status %d: %s\n", code, tc.cause)) {
				t.Errorf("output %q, exit status %d, want the cause %q", out, code, tc.cause)
			}
			if tc.started && !strings.HasPrefix(out, "changed\n") {
				t.Errorf("output %q does not report the containers it started", out)
			}
		})
	}

	// Compose 2.39.4 exits 0 in about a third of the runs that reach its wait
	// timeout. Every run must fail, whichever of the two finds it.
	t.Run("timeout", func(t *testing.T) {
		fromCompose, fromCheck := 0, 0
		for range 8 {
			p := newLiveProject(t)
			p.write(t, "services:\n"+service("web", offline+"    healthcheck: {test: [CMD, \"false\"], interval: 30s, start_period: 60s, retries: 5}\n"))
			out, code := p.run(t, nil, "up", p.dir, "auto", "true", "3")
			switch {
			case code != 0 && out == fmt.Sprintf("changed\ndocker compose up failed with exit status %d: %s\n", code, causeTimeout):
				fromCompose++
			case code == 1 && out == "changed\n"+readyStarting+"\n":
				fromCheck++
			default:
				t.Errorf("output %q, exit status %d, want a reported timeout", out, code)
			}
		}
		t.Logf("Compose reported %d of 8 timeouts, the readiness check the other %d", fromCompose, fromCheck)
	})

	t.Run("conflict", func(t *testing.T) {
		first, second := newLiveProject(t), newLiveProject(t)
		named := "services:\n" + service("web", offline+"    container_name: "+first.name+"-named\n")
		first.write(t, named)
		if out, code := first.run(t, nil, "up", first.dir, "auto", "false", "5"); code != 0 {
			t.Fatalf("first project: output %q, exit status %d", out, code)
		}
		second.write(t, named)
		out, code := second.run(t, nil, "up", second.dir, "auto", "false", "5")
		if code == 0 || !strings.HasSuffix(out, ": "+causeConflict+"\n") {
			t.Errorf("output %q, exit status %d, want the cause %q", out, code, causeConflict)
		}
	})
}
