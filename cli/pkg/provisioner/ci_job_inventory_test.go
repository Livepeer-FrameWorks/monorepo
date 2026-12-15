package provisioner

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func readCIWorkflow(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve source path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	workflow, err := os.ReadFile(filepath.Join(root, ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(workflow)
}

// ci-passed is the required check, so a job missing from its needs can fail
// without failing CI.
func TestCIPassedNeedsEveryJob(t *testing.T) {
	workflow := readCIWorkflow(t)
	jobs := workflow[strings.Index(workflow, "\njobs:\n"):]
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^  ([a-z0-9_-]+):$`).FindAllStringSubmatch(jobs, -1) {
		names = append(names, m[1])
	}
	needs := regexp.MustCompile(`(?ms)^  ci-passed:\n.*?    needs:\n\s+\[(.*?)\]`).FindStringSubmatch(jobs)
	if needs == nil {
		t.Fatal("ci-passed has no needs list")
	}
	var needed []string
	for _, n := range strings.Split(needs[1], ",") {
		if n = strings.TrimSpace(n); n != "" {
			needed = append(needed, n)
		}
	}
	// codecov-notify only forwards coverage and never fails a change.
	for _, name := range names {
		if name == "ci-passed" || name == "codecov-notify" {
			continue
		}
		if !slices.Contains(needed, name) {
			t.Errorf("ci-passed does not need job %s", name)
		}
	}
}

// The release reads one verdict, the CI workflow's, for the tag's commit, so the Ansible lint and molecule role tests
// and the release service image builds run in it, and CI passed waits for them.
func TestCIVerdictCoversAnsibleAndReleaseImages(t *testing.T) {
	workflow := readCIWorkflow(t)
	_, source, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	if _, err := os.Stat(filepath.Join(root, ".github/workflows/ansible.yml")); err == nil {
		t.Error("the Ansible checks run in a workflow of their own, whose result no release reads")
	}
	for _, job := range []string{"ansible-lint", "molecule", "node-tuning-cross-version", "docker-images"} {
		if !strings.Contains(workflow, "\n  "+job+":\n") {
			t.Errorf("ci.yml has no %s job", job)
		}
	}
	images := ciJob(t, workflow, "docker-images", "ansible-lint")
	for _, want := range []string{
		"matrix: ${{ fromJSON(needs.changes.outputs.docker_images) }}",
		"file: ${{ matrix.image.file }}",
		"push: false",
	} {
		if !strings.Contains(images, want) {
			t.Errorf("docker-images job lacks %q", want)
		}
	}
	changes := ciJob(t, workflow, "changes", "go-build")
	for _, want := range []string{"list-files: json", "CHANGED_FILES: ${{ steps.filter.outputs.dockerfiles_files }}", "' .github/release-components.json)"} {
		if !strings.Contains(changes, want) {
			t.Errorf("changes job doesn't list the release images from the changed Dockerfiles: lacks %q", want)
		}
	}
}

// A release tag reads the CI result of its commit, so a later master push
// must neither cancel a running master run nor a waiting one. Only a pull
// request's newer push replaces its earlier run.
func TestMasterCIRunsAreNeverCancelled(t *testing.T) {
	workflow := readCIWorkflow(t)
	block := regexp.MustCompile(`(?m)^concurrency:\n((?:  [^\n]*\n)+)`).FindStringSubmatch(workflow)
	if block == nil {
		t.Fatal("ci.yml has no workflow concurrency block")
	}
	if !strings.Contains(block[1], "cancel-in-progress: ${{ github.event_name == 'pull_request' }}\n") {
		t.Errorf("only pull request runs may cancel in progress:\n%s", block[1])
	}
	if !strings.Contains(block[1], "group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}\n") {
		t.Errorf("a push run must have a group of its own, or a third push cancels the waiting one:\n%s", block[1])
	}
}

// setup-go's built-in cache stores one key for every job, saved by whichever
// job finishes first: a 30-second job's near-empty build cache then stood in
// for every other job's. Each compiling job keeps a cache under its own key.
func TestGoJobsKeepABuildCacheOfTheirOwn(t *testing.T) {
	workflow := readCIWorkflow(t)
	for _, step := range regexp.MustCompile(`(?m)^      - uses: actions/setup-go@[^\n]*\n((?:        [^\n]*\n)*)`).FindAllStringSubmatch(workflow, -1) {
		if !strings.Contains(step[1], "cache: false") {
			t.Errorf("CI setup-go step uses the shared built-in cache:\n%s", step[0])
		}
	}
	seen := map[string]bool{}
	keys := regexp.MustCompile(`(?m)^      - uses: \./\.github/actions/setup-go\n        with:\n          cache-key: ([^\n]+)$`).FindAllStringSubmatch(workflow, -1)
	if len(keys) < 5 {
		t.Fatalf("only %d CI jobs set up Go with a cache of their own", len(keys))
	}
	for _, key := range keys {
		if seen[key[1]] {
			t.Errorf("two CI jobs share the Go cache key %s", key[1])
		}
		seen[key[1]] = true
	}
}

// The release builds restore the zig archive the CI workflow caches on master,
// which only matches when both install the same zig.
func TestReleaseZigIsTheOneCIKeepsCached(t *testing.T) {
	_, source, _, _ := runtime.Caller(0)
	release, err := os.ReadFile(filepath.Join(filepath.Dir(source), "../../../.github/workflows/release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	zig := regexp.MustCompile(`uses: mlugg/setup-zig@v2\n\s+with:\n\s+version: (\S+)\n`)
	ci := zig.FindAllStringSubmatch(readCIWorkflow(t), -1)
	if len(ci) != 1 {
		t.Fatalf("CI installs zig %d times with a pinned version, want once", len(ci))
	}
	uses := strings.Count(string(release), "uses: mlugg/setup-zig@")
	pinned := zig.FindAllStringSubmatch(string(release), -1)
	if uses == 0 || len(pinned) != uses {
		t.Fatalf("release installs zig %d times, %d of them pinned", uses, len(pinned))
	}
	for _, p := range pinned {
		if p[1] != ci[0][1] {
			t.Errorf("release installs zig %s, CI caches zig %s", p[1], ci[0][1])
		}
	}
}

// The Go test job runs every test once: the race-enabled pass writes the JUnit
// report and the coverage profile, instead of a second, coverage-only pass.
func TestGoTestJobRunsEachTestOnce(t *testing.T) {
	job := ciJob(t, readCIWorkflow(t), "go-test", "go-lint")
	commands := regexp.MustCompile(`(?m)^\s+run: make ([a-z0-9-]+)`).FindAllStringSubmatch(job, -1)
	var targets []string
	for _, c := range commands {
		targets = append(targets, c[1])
	}
	if !slices.Contains(targets, "test-junit") || slices.Contains(targets, "coverage") {
		t.Errorf("Go test job runs make %v, want test-junit and no separate coverage pass", targets)
	}
	makefile := readRepoFile(t, "Makefile")
	recipe := regexp.MustCompile(`(?m)^test-junit:[^\n]*\n(?:\t[^\n]*\n)*`).FindString(makefile)
	var passes []string
	for _, line := range strings.Split(recipe, "\n") {
		if strings.Contains(line, "go test ") {
			passes = append(passes, line)
		}
	}
	if len(passes) != 1 || !strings.Contains(passes[0], "-race") || !strings.Contains(passes[0], "-coverprofile=") || !strings.Contains(passes[0], "-coverpkg=./...") {
		t.Errorf("test-junit must run one go test pass with -race and coverage, got %q", passes)
	}
	if strings.Contains(recipe, "go mod tidy") || strings.Contains(recipe, "@latest") {
		t.Error("test-junit must neither rewrite go.mod nor install an unpinned tool")
	}
}

// Frontend lint runs pnpm lint and Prettier over the whole tree, so every file
// type they read must start it.
func TestFrontendLintRunsForEveryLintedFileType(t *testing.T) {
	workflow := readCIWorkflow(t)
	filter := func(name string) string {
		return regexp.MustCompile(`(?m)^            ` + name + `:\n(?:            #[^\n]*\n)*(?:              - [^\n]*\n)*`).FindString(workflow)
	}
	frontend, format := filter("frontend"), filter("format")
	if !strings.Contains(workflow, "if: needs.changes.outputs.frontend == 'true' || needs.changes.outputs.format == 'true' ||") {
		t.Fatal("Frontend lint does not run on the format filter")
	}
	for _, ext := range []string{"ts", "tsx", "mts", "cts", "js", "jsx", "mjs", "cjs", "svelte", "astro", "json", "css", "html", "gql", "graphql"} {
		if !strings.Contains(frontend, "'**/*."+ext+"'") {
			t.Errorf("frontend filter misses **/*.%s", ext)
		}
	}
	for _, ext := range []string{"md", "mdx", "yml", "yaml"} {
		if !strings.Contains(frontend+format, "'**/*."+ext+"'") {
			t.Errorf("Frontend lint filters miss **/*.%s", ext)
		}
	}
}

// upload-artifact leaves out hidden files and directories by default, so an upload whose path names one keeps them
// explicitly; otherwise the artifact is silently empty.
func TestArtifactUploadsOfHiddenPathsKeepThem(t *testing.T) {
	_, source, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	workflows, err := filepath.Glob(filepath.Join(root, ".github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	hidden := regexp.MustCompile(`^\s+(?:path: )?(?:\S*/)?\.[A-Za-z]`)
	for _, file := range workflows {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "uses: actions/upload-artifact@") {
				continue
			}
			// The step's other keys are indented deeper than its leading "- ".
			indent := len(line) - len(strings.TrimLeft(line, " -"))
			step := []string{}
			for _, next := range lines[i+1:] {
				if strings.TrimSpace(next) == "" || len(next)-len(strings.TrimLeft(next, " ")) < indent {
					break
				}
				step = append(step, next)
			}
			body := strings.Join(step, "\n")
			for _, entry := range step {
				if hidden.MatchString(entry) && !strings.Contains(body, "include-hidden-files: true") {
					t.Errorf("%s:%d uploads a hidden path without include-hidden-files: true", filepath.Base(file), i+1)
				}
			}
		}
	}
}
