package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// releaseJobs splits release.yml into its jobs and their needs.
func releaseJobs(t *testing.T) (bodies map[string]string, needs map[string][]string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	jobs := workflow[strings.Index(workflow, "\njobs:\n"):]
	headers := regexp.MustCompile(`(?m)^  ([a-z0-9-]+):$`).FindAllStringSubmatchIndex(jobs, -1)
	bodies, needs = map[string]string{}, map[string][]string{}
	for i, h := range headers {
		end := len(jobs)
		if i+1 < len(headers) {
			end = headers[i+1][0]
		}
		name, body := jobs[h[2]:h[3]], jobs[h[0]:end]
		bodies[name] = body
		if m := regexp.MustCompile(`(?m)^    needs:\s*\n?\s*\[([^\]]*)\]`).FindStringSubmatch(body); m != nil {
			for _, n := range strings.Split(m[1], ",") {
				needs[name] = append(needs[name], strings.TrimSpace(n))
			}
		} else if m := regexp.MustCompile(`(?m)^    needs:\n((?:      - [a-z0-9-]+\n)+)`).FindStringSubmatch(body); m != nil {
			for _, line := range strings.Split(strings.TrimSpace(m[1]), "\n") {
				needs[name] = append(needs[name], strings.TrimPrefix(strings.TrimSpace(line), "- "))
			}
		} else if m := regexp.MustCompile(`(?m)^    needs: ([a-z0-9-]+)$`).FindStringSubmatch(body); m != nil {
			needs[name] = []string{m[1]}
		}
	}
	return bodies, needs
}

func dependsOn(needs map[string][]string, job, on string) bool {
	seen := map[string]bool{}
	queue := []string{job}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, n := range needs[next] {
			if n == on {
				return true
			}
			if !seen[n] {
				seen[n] = true
				queue = append(queue, n)
			}
		}
	}
	return false
}

// CI takes hours, so no release job waits for its verdict: a final release publishes as soon as it is built, like a
// release candidate. The job that links the CI run stands alone and never waits for the run to complete.
func TestNoReleaseJobWaitsForCI(t *testing.T) {
	bodies, needs := releaseJobs(t)
	status := bodies["ci-status"]
	if !strings.Contains(status, "scripts/release-ci-status . --sha") || !strings.Contains(status, "actions: write") {
		t.Error("ci-status must link or dispatch the CI run of the tag's commit")
	}
	for name, body := range bodies {
		if dependsOn(needs, name, "ci-status") {
			t.Errorf("release job %s waits for the CI verdict job", name)
		}
		if name != "ci-status" && strings.Contains(body, "go run -C scripts/release-ci-status") {
			t.Errorf("release job %s reads the CI verdict", name)
		}
	}
}

// BuildKit's image comes from Docker Hub, whose token endpoint refuses anonymous runners (403) at times, so every job
// signs in to Docker Hub before setup-buildx pulls it.
func TestReleaseSignsInToDockerHubBeforeBuildx(t *testing.T) {
	bodies, _ := releaseJobs(t)
	var jobs int
	for name, body := range bodies {
		buildx := strings.Index(body, "docker/setup-buildx-action")
		if buildx < 0 {
			continue
		}
		jobs++
		login := strings.Index(body, "secrets.DOCKERHUB_TOKEN")
		if login < 0 || login > buildx {
			t.Errorf("release job %s sets up Buildx before signing in to Docker Hub", name)
		}
	}
	if jobs < 8 {
		t.Errorf("found Buildx in only %d release jobs; every image build and manifest merge sets it up", jobs)
	}
}

// The shared action caches the pinned collections and retries Galaxy; a job that
// installs them itself fails whenever Galaxy answers one request with an error.
func TestCIInstallsGalaxyDependenciesThroughTheSharedAction(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "make ansible-galaxy-install") || strings.Contains(line, "ansible-galaxy collection install") {
			t.Errorf("ci.yml:%d installs Galaxy dependencies without the shared action: %s", i+1, strings.TrimSpace(line))
		}
	}
}

// The action falls back to GitHub when Galaxy does not answer, so every pin of
// requirements.yml has to name the same version in requirements-github.yml.
func TestGalaxyFallbackPinsTheVersionsOfRequirements(t *testing.T) {
	repositories := map[string]string{
		"prometheus.prometheus":  "prometheus-community/ansible",
		"community.sops":         "ansible-collections/community.sops",
		"community.docker":       "ansible-collections/community.docker",
		"community.postgresql":   "ansible-collections/community.postgresql",
		"community.general":      "ansible-collections/community.general",
		"ansible.posix":          "ansible-collections/ansible.posix",
		"amazon.aws":             "ansible-collections/amazon.aws",
		"geerlingguy.postgresql": "geerlingguy/ansible-role-postgresql",
		"geerlingguy.redis":      "geerlingguy/ansible-role-redis",
		"idealista.clickhouse":   "idealista/clickhouse_role",
	}
	read := func(path ...string) string {
		data, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	github := map[string]string{}
	for _, m := range regexp.MustCompile(`https://github\.com/(\S+)\.git\n(?:    (?:type|scm): git\n)    version: "([^"]+)"`).FindAllStringSubmatch(read("ansible", "requirements-github.yml"), -1) {
		github[m[1]] = m[2]
	}
	pins := regexp.MustCompile(`(?m)^  - name: (\S+)\n    version: "([^"]+)"`).FindAllStringSubmatch(read("ansible", "requirements.yml"), -1)
	if len(pins) != len(repositories) {
		t.Errorf("requirements.yml pins %d collections and roles, this test knows the repositories of %d", len(pins), len(repositories))
	}
	for _, pin := range pins {
		if got := github[repositories[pin[1]]]; got != pin[2] {
			t.Errorf("requirements-github.yml has %s at %q, requirements.yml pins %q", pin[1], got, pin[2])
		}
	}
	if !strings.Contains(read(".github", "actions", "ansible-galaxy-deps", "action.yml"), "requirements-github.yml") {
		t.Error("the shared action does not fall back to requirements-github.yml")
	}
}

// Galaxy outages must not fail a local molecule run either: the CI action and
// the Makefile install through the one script that falls back to GitHub, and
// ansible-molecule-run installs before Molecule, whose dependency step otherwise
// asks Galaxy for community.docker.
func TestMakefileInstallsGalaxyDependenciesThroughTheFallbackScript(t *testing.T) {
	read := func(path ...string) string {
		data, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if !strings.Contains(read("scripts", "ansible-galaxy-deps.sh"), "requirements-github.yml") {
		t.Error("scripts/ansible-galaxy-deps.sh does not fall back to requirements-github.yml")
	}
	if !strings.Contains(read(".github", "actions", "ansible-galaxy-deps", "action.yml"), "scripts/ansible-galaxy-deps.sh") {
		t.Error("the shared action does not install through scripts/ansible-galaxy-deps.sh")
	}
	makefile := read("Makefile")
	install := regexp.MustCompile(`(?m)^ansible-galaxy-install:.*\n((?:\t.*\n)+)`).FindStringSubmatch(makefile)
	if install == nil || !strings.Contains(install[1], "scripts/ansible-galaxy-deps.sh") || strings.Contains(install[1], "ansible-galaxy collection install") {
		t.Error("make ansible-galaxy-install does not install through scripts/ansible-galaxy-deps.sh")
	}
	// The Makefile installs inside the lint image; the GitHub fallback clones with git.
	if !regexp.MustCompile(`apt-get install[^\n]*\bgit\b`).MatchString(read("ansible", "lint.Dockerfile")) {
		t.Error("ansible/lint.Dockerfile has no git, so the GitHub fallback cannot clone the collections")
	}
	run := regexp.MustCompile(`(?m)^ansible-molecule-run:(.*)$`).FindStringSubmatch(makefile)
	if run == nil || !strings.Contains(run[1], "ansible-galaxy-install") {
		t.Error("make ansible-molecule-run runs Molecule without installing the collections first")
	}
}
