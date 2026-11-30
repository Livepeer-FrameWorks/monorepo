package provisioner

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
	// timeout, with or without the script, so this waits for one it reports.
	t.Run("timeout", func(t *testing.T) {
		for range 8 {
			p := newLiveProject(t)
			p.write(t, "services:\n"+service("web", offline+"    healthcheck: {test: [CMD, \"false\"], interval: 30s, start_period: 60s, retries: 5}\n"))
			out, code := p.run(t, nil, "up", p.dir, "auto", "true", "3")
			if code == 0 && out == "changed\n" {
				continue
			}
			if want := fmt.Sprintf("changed\ndocker compose up failed with exit status %d: %s\n", code, causeTimeout); out != want {
				t.Errorf("output %q, want %q", out, want)
			}
			return
		}
		t.Skip("Compose reported success at every wait timeout")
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
