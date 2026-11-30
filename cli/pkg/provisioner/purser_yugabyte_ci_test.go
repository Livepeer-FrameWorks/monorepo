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
	modules := map[string]string{"github.com/Livepeer-FrameWorks/monorepo/pkg": "pkg"}
	for _, root := range roots {
		module, _, _ := strings.Cut(root, "/")
		modules["frameworks/"+module] = module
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

// yugabyteContractPackages returns the module's packages that a service's
// contract target tests, through every target it depends on.
func yugabyteContractPackages(t *testing.T, targets map[string]*makeTarget, module, start string) []string {
	t.Helper()
	if targets[start] == nil {
		t.Fatalf("the Makefile has no %s target", start)
	}
	invocation := regexp.MustCompile(`\$\(CONTRACT_GO_TEST\) ` + module + ` yugabyte/\S+`)
	packages, seen := map[string]bool{}, map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		target := targets[name]
		if target == nil || seen[name] {
			return
		}
		seen[name] = true
		for _, prerequisite := range target.prereqs {
			visit(prerequisite)
		}
		for _, line := range target.recipe {
			if !invocation.MatchString(line.text) {
				continue
			}
			for _, match := range regexp.MustCompile(`\./(internal/[a-z/]+[a-z])/?(?:\s|$)`).FindAllStringSubmatch(line.text, -1) {
				packages[module+"/"+match[1]] = true
			}
		}
	}
	visit(start)
	roots := make([]string, 0, len(packages))
	for name := range packages {
		roots = append(roots, name)
	}
	sort.Strings(roots)
	return roots
}

// A service's Yugabyte contracts run when anything they build with changes: in
// the shared-path jobs for yugabyte_core, otherwise in the service job.
func TestYugabyteCIRunsForEverythingServiceContractsBuildWith(t *testing.T) {
	workflow := readCIWorkflow(t)
	core := ciFilterPatterns(t, workflow, "yugabyte_core")
	targets := parseMakeTargets(readRepoFile(t, "Makefile"))
	for _, service := range []struct {
		// name is the filter's, after yugabyte_; target is the one in the Make target.
		name, target, module string
		// packages is how many of the module's packages the contracts test.
		packages int
		// related are non-Go and other paths the contracts depend on.
		related []string
	}{
		{"purser", "purser", "api_billing", 5, []string{
			"api_billing/internal/subscriptions/change.go",
			"api_billing/internal/database/queries/webhooks.sql",
			"api_billing/internal/datamigrations/testdata/eurofxref-hist.xml",
			"api_billing/cmd/purser/main.go",
			"pkg/proto/purser.proto", "pkg/database/sql/schema/purser.sql",
		}},
		{"quartermaster", "quartermaster", "api_tenants", 3, []string{
			"api_tenants/internal/grpc/server.go",
			"api_tenants/internal/database/queries/cluster_access.sql",
			"api_tenants/cmd/quartermaster/main.go",
			"pkg/proto/quartermaster.proto", "pkg/database/sql/schema/quartermaster.sql",
		}},
		{"foghorn", "foghorn", "api_balancing", 6, []string{
			"api_balancing/internal/database/queries/artifact_reconciliation.sql",
			"api_balancing/internal/state/bandwidth_reservations.lua",
			"api_balancing/cmd/foghorn/main.go",
			"pkg/proto/foghorn.proto", "pkg/proto/ipc.proto",
			"pkg/database/sql/schema/foghorn.sql",
			"pkg/database/sql/migrations/foghorn/v0.3.17/expand/004_media_index_version.sql",
		}},
		{"lookout", "lookout", "api_incidents", 4, []string{
			"api_incidents/internal/database/queries/incidents.sql",
			"api_incidents/cmd/lookout/main.go",
			"pkg/database/sql/schema/lookout.sql",
		}},
		{"bosun", "bosun", "api_webhooks", 1, []string{
			"api_webhooks/cmd/bosun/main.go",
			"pkg/proto/bosun.proto", "pkg/database/sql/schema/bosun.sql",
		}},
		{"navigator", "navigator", "api_dns", 2, []string{
			"api_dns/internal/database/queries/certificates.sql",
			"api_dns/cmd/navigator/main.go",
			"pkg/database/sql/schema/navigator.sql",
		}},
		{"network_observer", "network-observer", "api_network_observer", 1, []string{
			"api_network_observer/cmd/network-observer/main.go",
			"pkg/database/sql/schema/network_observer.sql",
		}},
		{"periscope", "periscope-metering", "api_analytics_query", 1, []string{
			"api_analytics_query/internal/database/queries/metering.sql",
			"pkg/database/sql/schema/periscope.sql",
		}},
		{"skipper", "skipper", "api_consultant", 1, []string{
			"api_consultant/internal/database/queries/knowledge.sql",
			"pkg/database/sql/schema/skipper.sql",
		}},
		{"commodore", "commodore", "api_control", 3, []string{
			"api_control/internal/database/queries/media_authority.sql",
			"api_control/cmd/commodore/main.go",
			"pkg/proto/commodore.proto", "pkg/database/sql/schema/commodore.sql",
		}},
	} {
		t.Run(service.name, func(t *testing.T) {
			filter := "yugabyte_" + service.name
			own := ciFilterPatterns(t, workflow, filter)
			roots := yugabyteContractPackages(t, targets, service.module, "verify-yugabyte-"+service.target+"-contracts")
			if len(roots) != service.packages {
				t.Errorf("the contracts test %d packages, want %d: %v", len(roots), service.packages, roots)
			}
			starts := func(path string) bool { return ciFilterMatches(core, path) || ciFilterMatches(own, path) }
			for _, directory := range repoPackagesBuiltBy(t, "schema_verify", roots) {
				if !starts(directory + "/changed.go") {
					t.Errorf("a change to %s doesn't start the contracts", directory)
				}
			}
			for _, path := range append([]string{service.module + "/go.mod", service.module + "/go.sum", "pkg/go.mod", "pkg/go.sum"}, service.related...) {
				if !starts(path) {
					t.Errorf("a change to %s doesn't start the contracts", path)
				}
			}
			for _, path := range []string{
				"website_docs/src/content/docs/builders/billing.mdx", "docs/architecture/tls.md",
				"api_forms/cmd/steward/main.go", "website_application/src/app.html",
			} {
				if starts(path) {
					t.Errorf("an unrelated change to %s starts the contracts", path)
				}
			}
			if !strings.Contains(workflow, "        if: needs.changes.outputs."+filter+" == 'true'\n        run: make verify-yugabyte-service SERVICE="+service.target+"\n") {
				t.Error("the Yugabyte service job has no step for this service")
			}
			if !strings.Contains(workflow, "      "+filter+": ${{ steps.filter.outputs."+filter+" }}\n") {
				t.Errorf("the changes job doesn't output %s", filter)
			}
			if !strings.Contains(ciJobCondition(t, workflow, "database-yugabyte-services"), "needs.changes.outputs."+filter+" == 'true'") {
				t.Error("this filter alone doesn't start the Yugabyte service job")
			}
		})
	}

	condition := func(job string) string { return ciJobCondition(t, workflow, job) }
	// Exactly one of the two jobs runs the contracts: the shared-path jobs for a
	// core change or a manual run, the service job otherwise.
	if got := condition("database-yugabyte"); got != "needs.changes.outputs.yugabyte_core == 'true' || github.event_name == 'workflow_dispatch'" {
		t.Errorf("shared-path Yugabyte jobs run when %s", got)
	}
	if got := condition("database-yugabyte-services"); !strings.HasPrefix(got, "github.event_name != 'workflow_dispatch' && needs.changes.outputs.yugabyte_core != 'true' && (") {
		t.Errorf("the Yugabyte service job can run beside the shared-path jobs: %s", got)
	}
}

// ciJobCondition returns a job's own `if` expression.
func ciJobCondition(t *testing.T, workflow, job string) string {
	t.Helper()
	block := regexp.MustCompile(`(?m)^  ` + job + `:\n(?:(?:    [^\n]*)?\n)*`).FindString(workflow)
	match := regexp.MustCompile(`(?m)^    if: ([^\n]*)$`).FindStringSubmatch(block)
	if match == nil {
		t.Fatalf("job %s has no condition", job)
	}
	return match[1]
}
