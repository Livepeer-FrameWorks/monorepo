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

// Every job that publishes a release surface (an image track, the GitHub release, the gitops channels) waits for the
// CI gate, so a final release cannot publish from a commit whose CI failed.
func TestReleasePublishesOnlyAfterTheCIGate(t *testing.T) {
	bodies, needs := releaseJobs(t)
	publishing := regexp.MustCompile(`imagetools create|scripts/release-assets|gh pr create|git push`)
	var found []string
	for name, body := range bodies {
		if !publishing.MatchString(body) {
			continue
		}
		found = append(found, name)
		if !dependsOn(needs, name, "ci-gate") {
			t.Errorf("release job %s publishes without waiting for ci-gate", name)
		}
	}
	if len(found) < 5 {
		t.Errorf("found only %v publishing jobs; the merge jobs, manifest and update-env all publish", found)
	}
	for name := range bodies {
		if dependsOn(needs, name, "ci-status") {
			t.Errorf("release job %s waits for the release candidate CI report", name)
		}
	}
}

// The gate blocks only final releases; a release candidate passes it at once and gets its verdict reported instead.
func TestCIGateBlocksFinalReleasesAndReportsCandidates(t *testing.T) {
	bodies, needs := releaseJobs(t)
	gate, report := bodies["ci-gate"], bodies["ci-status"]
	if gate == "" || report == "" {
		t.Fatal("release.yml has no ci-gate and ci-status jobs")
	}
	for name, body := range map[string]string{"ci-gate": gate, "ci-status": report} {
		if len(needs[name]) != 1 || needs[name][0] != "classify-release" {
			t.Errorf("%s needs %v, want only classify-release", name, needs[name])
		}
		if !strings.Contains(body, "actions: write") {
			t.Errorf("%s cannot dispatch CI without actions: write", name)
		}
	}
	if strings.Contains(gate, "\n    if:") {
		t.Error("ci-gate must run for every tag, or the jobs that need it are skipped for release candidates")
	}
	steps := strings.Split(gate, "\n      - ")[1:]
	for _, step := range steps {
		if !strings.Contains(step, "if: needs.classify-release.outputs.channel == 'stable'") {
			t.Errorf("ci-gate step runs for release candidates too:\n%s", step)
		}
	}
	if !strings.Contains(gate, "scripts/release-ci-status . --mode gate --full") {
		t.Error("ci-gate must require a passed dispatched run of every CI job")
	}
	if !strings.Contains(report, "if: needs.classify-release.outputs.channel != 'stable'") || !strings.Contains(report, "scripts/release-ci-status . --mode report") {
		t.Error("ci-status must report the verdict for release candidates only")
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
