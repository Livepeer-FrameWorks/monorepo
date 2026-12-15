package provisioner

import (
	"encoding/json"
	"fmt"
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
	patterns, err := parseCIFilter(workflow, name)
	if err != nil {
		t.Fatal(err)
	}
	return patterns
}

var (
	ciFilterEntry   = regexp.MustCompile(`^ {12,}- '([A-Za-z0-9_./*-]+)'$`)
	makeInvocation  = regexp.MustCompile(`\$[({]MAKE[)}]|(?:^|[\s;&|@(+-])g?make\s`)
	contractCommand = regexp.MustCompile(`\$\(CONTRACT_GO_TEST\) ([a-z_]+) ([a-z]+/\S+) (.*)$`)
	shellWord       = regexp.MustCompile(`^\s*((?:'[^']*'|"[^"]*"|[^\s'"])+)`)
	goTestValueFlag = regexp.MustCompile(`^-(?:p|parallel|run|skip|tags|timeout)$`)
	goTestFlag      = regexp.MustCompile(`^-(?:v|race|(?:count|p|parallel|run|skip|tags|timeout)=.+)$`)
	goPackagePath   = regexp.MustCompile(`^\./([A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*)/?$`)
)

// parseCIFilter fails on any entry ciFilterMatches can't match the way
// paths-filter does, such as an exclusion, rather than leaving it out.
func parseCIFilter(workflow, name string) ([]string, error) {
	_, rest, found := strings.Cut(workflow, "\n            "+name+":\n")
	if !found {
		if rest, found = strings.CutPrefix(workflow, "            "+name+":\n"); !found {
			return nil, fmt.Errorf("ci.yml has no %s filter", name)
		}
	}
	if strings.Contains(rest, "\n            "+name+":") {
		return nil, fmt.Errorf("ci.yml has more than one %s filter", name)
	}
	var patterns []string
	for _, line := range strings.Split(rest, "\n") {
		content := strings.TrimLeft(line, " ")
		if strings.TrimSpace(content) == "" || strings.HasPrefix(content, "#") {
			continue
		}
		if indent := len(line) - len(content); indent < 12 || indent == 12 && !strings.HasPrefix(content, "-") {
			break
		}
		entry := ciFilterEntry.FindStringSubmatch(line)
		if entry == nil {
			return nil, fmt.Errorf("the %s filter has an entry these tests can't read: %s", name, content)
		}
		for _, segment := range strings.Split(entry[1], "/") {
			if strings.Contains(segment, "**") && segment != "**" {
				return nil, fmt.Errorf("the %s filter uses ** inside a path segment: %s", name, entry[1])
			}
		}
		patterns = append(patterns, entry[1])
	}
	if len(patterns) == 0 {
		return nil, fmt.Errorf("the %s filter is empty", name)
	}
	return patterns, nil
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
// contract target tests, through every target it depends on. It fails on
// anything it can't follow, such as a nested make call.
func yugabyteContractPackages(targets map[string]*makeTarget, module, start string) ([]string, error) {
	if targets[start] == nil {
		return nil, fmt.Errorf("the Makefile has no %s target", start)
	}
	packages, seen := map[string]bool{}, map[string]bool{}
	var visit func(name string) error
	visit = func(name string) error {
		if seen[name] {
			return nil
		}
		seen[name] = true
		target, ok := resolveMakeTarget(targets, name)
		if !ok {
			return fmt.Errorf("%s depends on %q, which isn't a target these tests can read", start, name)
		}
		if len(makePatternStems(targets, name)) > 1 {
			return fmt.Errorf("%s depends on %q, which more than one pattern rule makes", start, name)
		}
		for _, prerequisite := range target.prereqs {
			if err := visit(prerequisite); err != nil {
				return err
			}
		}
		for _, line := range target.recipe {
			if makeInvocation.MatchString(line.text) {
				return fmt.Errorf("%s calls make, which these tests don't follow:%s", name, line.text)
			}
			tested, err := contractTestPackages(line.text, module)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			for _, directory := range tested {
				packages[module+"/"+directory] = true
			}
		}
		return nil
	}
	if err := visit(start); err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(packages))
	for name := range packages {
		roots = append(roots, name)
	}
	sort.Strings(roots)
	return roots, nil
}

// contractTestPackages returns the packages a recipe line's Yugabyte contract
// run tests, or none when the line doesn't run one for the module.
func contractTestPackages(line, module string) ([]string, error) {
	runs := strings.Count(line, "$(CONTRACT_GO_TEST)")
	if runs == 0 {
		return nil, nil
	}
	match := contractCommand.FindStringSubmatch(line)
	if match == nil || runs > 1 {
		return nil, fmt.Errorf("can't read the contract run:%s", line)
	}
	if match[1] != module || !strings.HasPrefix(match[2], "yugabyte/") {
		return nil, nil
	}
	return goTestPackages(match[3])
}

// goTestPackages returns the package directories in a go test command's
// arguments, without the leading ./. Every argument must be a known flag, the
// value of one, or a package directory: a flag such as -C changes what a
// directory means.
func goTestPackages(arguments string) ([]string, error) {
	var packages []string
	for rest := arguments; strings.TrimSpace(rest) != ""; {
		word := shellWord.FindStringSubmatch(rest)
		if word == nil {
			return nil, fmt.Errorf("can't read the arguments from %q", rest)
		}
		rest = rest[len(word[0]):]
		switch {
		case goTestValueFlag.MatchString(word[1]):
			value := shellWord.FindStringSubmatch(rest)
			if value == nil {
				return nil, fmt.Errorf("%s has no value in %q", word[1], arguments)
			}
			rest = rest[len(value[0]):]
		case goTestFlag.MatchString(word[1]):
		default:
			directory := goPackagePath.FindStringSubmatch(word[1])
			if directory == nil {
				return nil, fmt.Errorf("%q isn't a package directory these tests can read", word[1])
			}
			packages = append(packages, directory[1])
		}
	}
	if len(packages) == 0 {
		return nil, fmt.Errorf("no package in %q", arguments)
	}
	return packages, nil
}

// A service's Yugabyte contracts run when anything they build with changes: in
// the shared-path jobs for yugabyte_core, otherwise in the service job.
func TestYugabyteCIRunsForEverythingServiceContractsBuildWith(t *testing.T) {
	workflow := readCIWorkflow(t)
	core := ciFilterPatterns(t, workflow, "yugabyte_core")
	targets := parseMakeTargets(readRepoFile(t, "Makefile"))
	serviceFilters := ciYugabyteServiceFilters(t, workflow)
	for _, service := range []struct {
		// name is the filter's, after yugabyte_; target is the one in the Make target.
		name, target, module string
		// packages is how many of the module's packages the contracts test.
		packages int
		// related are non-Go and other paths the contracts depend on.
		related []string
	}{
		{"purser", "purser", "api_billing", 4, []string{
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
		{"lookout", "lookout", "api_incidents", 5, []string{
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
			roots, err := yugabyteContractPackages(targets, service.module, "verify-yugabyte-"+service.target+"-contracts")
			if err != nil {
				t.Fatal(err)
			}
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
			if got := serviceFilters[filter]; got != service.target {
				t.Errorf("a %s change lists the Yugabyte service job SERVICE=%q, want %q", filter, got, service.target)
			}
		})
	}
	if len(serviceFilters) != 10 {
		t.Errorf("the changes job maps %d service filters, want the 10 above: %v", len(serviceFilters), serviceFilters)
	}
	if got := ciJobCondition(t, workflow, "database-yugabyte-services"); !strings.HasSuffix(got, " && needs.changes.outputs.yugabyte_service_count != '0'") {
		t.Errorf("a service filter alone doesn't start the Yugabyte service job: %s", got)
	}

	condition := func(job string) string { return ciJobCondition(t, workflow, job) }
	// Exactly one of the two jobs runs the contracts: the shared-path jobs for a
	// core change or a manual run, the service job otherwise.
	if got := condition("database-yugabyte"); got != "needs.changes.outputs.yugabyte_core == 'true' || github.event_name == 'workflow_dispatch'" {
		t.Errorf("shared-path Yugabyte jobs run when %s", got)
	}
	if got := condition("database-yugabyte-services"); !strings.HasPrefix(got, "github.event_name != 'workflow_dispatch' && needs.changes.outputs.yugabyte_core != 'true' && ") {
		t.Errorf("the Yugabyte service job can run beside the shared-path jobs: %s", got)
	}
}

// ciYugabyteServiceFilters returns the changes job's map from each yugabyte_<service> paths filter to the SERVICE of
// make verify-yugabyte-service it starts. It fails unless the service job runs one matrix job per listed service.
func ciYugabyteServiceFilters(t *testing.T, workflow string) map[string]string {
	t.Helper()
	changes := ciJob(t, workflow, "changes", "go-build")
	match := regexp.MustCompile(`(?m)^          YUGABYTE_SERVICE_FILTERS: '([^']*)'$`).FindStringSubmatch(changes)
	if match == nil {
		t.Fatal("changes CI job defines no YUGABYTE_SERVICE_FILTERS")
	}
	filters := map[string]string{}
	if err := json.Unmarshal([]byte(match[1]), &filters); err != nil {
		t.Fatalf("YUGABYTE_SERVICE_FILTERS: %v", err)
	}
	if !strings.Contains(changes, "CHANGED_FILTERS: ${{ steps.filter.outputs.changes }}") ||
		!strings.Contains(changes, "yugabyte_services: ${{ steps.yugabyte_services.outputs.matrix }}") {
		t.Fatal("changes CI job must list the services of the changed filters as its yugabyte_services output")
	}
	job := ciJob(t, workflow, "database-yugabyte-services", "database-explain-audit")
	if !strings.Contains(job, "matrix: ${{ fromJSON(needs.changes.outputs.yugabyte_services) }}") ||
		!strings.Contains(job, "run: make verify-yugabyte-service SERVICE=${{ matrix.service }}\n") {
		t.Fatal("database-yugabyte-services must run one matrix job per listed service")
	}
	return filters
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

func TestGoTestPackagesReadsEveryPackageArgument(t *testing.T) {
	for arguments, want := range map[string]string{
		" -tags schema_verify -run '^TestA$$' -count=1 ./internal/grpc/":   "internal/grpc",
		` -run "./not/a/package" ./internal/x402 ./internal/media_index/`:  "internal/x402 internal/media_index",
		" -p 1 -parallel 1 -v -race -count=1 -timeout=60m ./internal/grpc": "internal/grpc",
		" -run '$(TESTS)' ./cmd/service ./database/":                       "cmd/service database",
		" -run '^($(TESTS))$$' -timeout 600s ./Internal/v2-api":            "Internal/v2-api",
	} {
		if got, err := goTestPackages(arguments); err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s: got %q, %v, want %q", arguments, got, err, want)
		}
	}
	for _, arguments := range []string{
		" -count=1 ./...", " ./internal/grpc/...", " ./internal/grpc ./internal/a+b", " ./internal/grpc ../other",
		" ./internal/grpc .", " ./internal/grpc $(MORE_PACKAGES)", " ./internal/grpc ./$(PACKAGE)", " ./internal/grpc ./internal/a;",
		" ./internal/grpc './internal/quoted'", " ./internal/grpc $$packages", " ./internal/grpc frameworks/service/internal/x",
		" -C ../other ./internal/grpc", " -C=../other ./internal/grpc", " ./internal/grpc -args ./x", " ./internal/grpc -run",
		" -modfile=other.mod ./internal/grpc", " -overlay=x.json ./internal/grpc",
		" ./internal/grpc \\", " -run '^TestA$$'", " -run 'unclosed ./internal/grpc",
	} {
		if got, err := goTestPackages(arguments); err == nil {
			t.Errorf("%s: read as %q instead of being rejected", arguments, got)
		}
	}
}

func TestYugabyteContractPackagesRejectsWhatItCannotFollow(t *testing.T) {
	const run = "\t@$(CONTRACT_GO_TEST) api_x yugabyte/x -run '^TestA$$' ./internal/grpc/\n"
	for makefile, want := range map[string]string{
		"start: shared\n" + run + "shared:\n\t@echo ready\n": "api_x/internal/grpc",
		"start: more\nmore:\n" + run:                         "api_x/internal/grpc",
		"start: more-a\nmore-%:\n" + run:                     "api_x/internal/grpc",
	} {
		if got, err := yugabyteContractPackages(parseMakeTargets(makefile), "api_x", "start"); err != nil || strings.Join(got, " ") != want {
			t.Errorf("%q: got %q, %v, want %q", makefile, got, err, want)
		}
	}
	for _, makefile := range []string{
		"start:\n" + run + "\t@$(MAKE) more\n",
		"start:\n" + run + "\t@${MAKE} more\n",
		"start:\n" + run + "\t@cd x && make more\n",
		"start: more\n" + run + "more:\n\t@$(MAKE) others\n",
		"start: $(MORE)\n" + run,
		"start: missing\n" + run,
		"start:\n" + run + "\t@$(CONTRACT_GO_TEST) api_x yugabyte/y ./...\n",
		"start:\n" + run + "\t@$(CONTRACT_GO_TEST) $(MODULE) yugabyte/y ./internal/y\n",
		"start:\n" + run + "\t@$(CONTRACT_GO_TEST)  api_x yugabyte/y ./internal/y\n",
		"other:\n" + run,
		"start: more-a\nmore-%:\n" + run + "mor%:\n\t@echo ok\n",
	} {
		if got, err := yugabyteContractPackages(parseMakeTargets(makefile), "api_x", "start"); err == nil {
			t.Errorf("%q: read as %q instead of being rejected", makefile, got)
		}
	}
}

func TestCIFilterRejectsPatternsItCannotMatch(t *testing.T) {
	filter := func(entries string) string {
		return "            yugabyte_x:\n              - 'pkg/**'\n" + entries + "            yugabyte_y:\n              - 'docs/**'\n"
	}
	for entries, want := range map[string]string{
		"":                                   "pkg/**",
		"              - 'a/*.go'\n":         "pkg/** a/*.go",
		"              - 'a/**/b_c-d.sql'\n": "pkg/** a/**/b_c-d.sql",
		"              - '.github/**'\n":     "pkg/** .github/**",
		"              # a comment\n\n              - 'a/b'\n": "pkg/** a/b",
	} {
		if got, err := parseCIFilter(filter(entries), "yugabyte_x"); err != nil || strings.Join(got, " ") != want {
			t.Errorf("%q: got %q, %v, want %q", entries, got, err, want)
		}
	}
	for _, entry := range []string{
		"'!pkg/auth/**'", "'pkg/{a,b}/**'", "'pkg/?.go'", "'pkg/[ab].go'", "'pkg/@(a|b)/**'", "'pkg/+(a)/**'", "'pkg/!(a)/**'",
		"'pkg/a**'", "'pkg/**.go'", "'pkg/***'", `'pkg/\*'`, `"!pkg/auth/**"`, "!pkg/auth/**", "pkg/a", "added: 'pkg/**'", "*shared", "''",
	} {
		if got, err := parseCIFilter(filter("              - "+entry+"\n"), "yugabyte_x"); err == nil {
			t.Errorf("%s: read as %q instead of being rejected", entry, got)
		}
		if got, err := parseCIFilter(filter("              # a comment\n              - "+entry+"\n"), "yugabyte_x"); err == nil {
			t.Errorf("%s after a comment: read as %q instead of being rejected", entry, got)
		}
	}
	if _, err := parseCIFilter(filter(""), "yugabyte_z"); err == nil {
		t.Error("a missing filter wasn't rejected")
	}
}
