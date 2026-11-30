package provisioner

import (
	"go/build"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// ciFilterPatterns returns the paths of one paths-filter entry in ci.yml.
func ciFilterPatterns(t *testing.T, workflow, name string) []string {
	t.Helper()
	block := regexp.MustCompile(`(?m)^            ` + name + `:\n(?:              - [^\n]*\n)*`).FindString(workflow)
	var patterns []string
	for _, match := range regexp.MustCompile(`- '([^']+)'`).FindAllStringSubmatch(block, -1) {
		patterns = append(patterns, match[1])
	}
	if len(patterns) == 0 {
		t.Fatalf("ci.yml has no %s filter", name)
	}
	return patterns
}

// ciFilterMatches applies the two wildcards these filters use: ** crosses
// directories and * stays inside one.
func ciFilterMatches(patterns []string, path string) bool {
	for _, pattern := range patterns {
		expression := regexp.QuoteMeta(pattern)
		expression = strings.ReplaceAll(expression, `\*\*/`, `(?:.*/)?`)
		expression = strings.ReplaceAll(expression, `\*\*`, `.*`)
		expression = strings.ReplaceAll(expression, `\*`, `[^/]*`)
		if regexp.MustCompile(`^` + expression + `$`).MatchString(path) {
			return true
		}
	}
	return false
}

// repoPackagesBuiltBy returns the repo directories the given packages' tests
// build with, test-only imports included.
func repoPackagesBuiltBy(t *testing.T, buildTag string, roots []string) []string {
	t.Helper()
	modules := map[string]string{
		"frameworks/api_billing":                      "api_billing",
		"github.com/Livepeer-FrameWorks/monorepo/pkg": "pkg",
	}
	context := build.Default
	context.BuildTags = append(context.BuildTags, buildTag)
	seen := map[string]bool{}
	var visit func(directory string, tests bool)
	visit = func(directory string, tests bool) {
		if seen[directory] {
			return
		}
		seen[directory] = true
		found, err := context.ImportDir(filepath.Join("../../..", directory), 0)
		if err != nil {
			t.Fatalf("read package %s: %v", directory, err)
		}
		imports := found.Imports
		if tests {
			imports = append(append(append([]string{}, imports...), found.TestImports...), found.XTestImports...)
		}
		for _, path := range imports {
			for module, moduleDirectory := range modules {
				if path == module || strings.HasPrefix(path, module+"/") {
					visit(moduleDirectory+strings.TrimPrefix(path, module), false)
				}
			}
		}
	}
	// The roots' test imports count even when another root imports the package.
	for _, root := range roots {
		delete(seen, root)
		visit(root, true)
	}
	directories := make([]string, 0, len(seen))
	for directory := range seen {
		directories = append(directories, directory)
	}
	sort.Strings(directories)
	return directories
}

// Purser's Yugabyte contracts run when anything they build with changes: in the
// shared-path jobs for yugabyte_core, otherwise in the service job.
func TestPurserYugabyteCIRunsForEverythingItsContractsBuildWith(t *testing.T) {
	workflow := readCIWorkflow(t)
	core := ciFilterPatterns(t, workflow, "yugabyte_core")
	purser := ciFilterPatterns(t, workflow, "yugabyte_purser")

	target := parseMakeTargets(readRepoFile(t, "Makefile"))["verify-yugabyte-purser-contracts"]
	if target == nil {
		t.Fatal("the Makefile has no verify-yugabyte-purser-contracts target")
	}
	packages := map[string]bool{}
	for _, line := range target.recipe {
		for _, match := range regexp.MustCompile(`\./(internal/[a-z/]+[a-z])/?(?:\s|$)`).FindAllStringSubmatch(line.text, -1) {
			packages["api_billing/"+match[1]] = true
		}
	}
	var roots []string
	for name := range packages {
		roots = append(roots, name)
	}
	sort.Strings(roots)
	if len(roots) < 5 {
		t.Fatalf("Purser's Yugabyte contracts name only %v", roots)
	}

	starts := func(path string) bool { return ciFilterMatches(core, path) || ciFilterMatches(purser, path) }
	for _, directory := range repoPackagesBuiltBy(t, "schema_verify", roots) {
		if !starts(directory + "/changed.go") {
			t.Errorf("a change to %s doesn't start Purser's Yugabyte contracts", directory)
		}
	}
	for _, path := range []string{
		"api_billing/internal/subscriptions/change.go",
		"api_billing/internal/database/queries/webhooks.sql",
		"api_billing/internal/datamigrations/testdata/eurofxref-hist.xml",
		"api_billing/cmd/purser/main.go",
		"api_billing/go.mod", "api_billing/go.sum", "pkg/go.mod", "pkg/go.sum",
		"pkg/proto/purser.proto", "pkg/database/sql/schema/purser.sql",
	} {
		if !starts(path) {
			t.Errorf("a change to %s doesn't start Purser's Yugabyte contracts", path)
		}
	}
	for _, path := range []string{
		"website_docs/src/content/docs/builders/billing.mdx", "docs/architecture/tls.md",
		"api_dns/internal/store/store.go", "website_application/src/app.html",
	} {
		if starts(path) {
			t.Errorf("an unrelated change to %s starts Purser's Yugabyte contracts", path)
		}
	}

	condition := func(job string) string {
		block := regexp.MustCompile(`(?m)^  ` + job + `:\n(?:(?:    [^\n]*)?\n)*`).FindString(workflow)
		match := regexp.MustCompile(`(?m)^    if: ([^\n]*)$`).FindStringSubmatch(block)
		if match == nil {
			t.Fatalf("job %s has no condition", job)
		}
		return match[1]
	}
	// Exactly one of the two jobs runs the contracts: the shared-path jobs for a
	// core change or a manual run, the service job otherwise.
	if got := condition("database-yugabyte"); got != "needs.changes.outputs.yugabyte_core == 'true' || github.event_name == 'workflow_dispatch'" {
		t.Errorf("shared-path Yugabyte jobs run when %s", got)
	}
	service := condition("database-yugabyte-services")
	if !strings.HasPrefix(service, "github.event_name != 'workflow_dispatch' && needs.changes.outputs.yugabyte_core != 'true' && (") ||
		!strings.Contains(service, "needs.changes.outputs.yugabyte_purser == 'true'") {
		t.Errorf("the Yugabyte service job doesn't run for Purser on its own: %s", service)
	}
	if !strings.Contains(workflow, "        if: needs.changes.outputs.yugabyte_purser == 'true'\n        run: make verify-yugabyte-service SERVICE=purser\n") {
		t.Error("the Yugabyte service job has no Purser step")
	}
	if !strings.Contains(workflow, "      yugabyte_purser: ${{ steps.filter.outputs.yugabyte_purser }}\n") {
		t.Error("the changes job doesn't output yugabyte_purser")
	}
}
