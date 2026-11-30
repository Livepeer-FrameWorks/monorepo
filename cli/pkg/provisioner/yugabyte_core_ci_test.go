package provisioner

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	repoScriptReference = regexp.MustCompile(`\bscripts/[A-Za-z0-9_./-]*[A-Za-z0-9_]`)
	infraCollectionName = regexp.MustCompile(`\bframeworks\.infra\.([a-z0-9_]+)`)
	anyContractModule   = regexp.MustCompile(`\$\(CONTRACT_GO_TEST\) [a-z_]+ `)
	otherMakeCall       = regexp.MustCompile(`((?:\$\{MAKE\}|(?:^|[\s;&|@(])(?:g?make))\s+\S+)`)
	goBuildTag          = regexp.MustCompile(`(?:^|\s)-tags (\S+)`)
)

// yugabyteCoreJobTargets returns every Make target the shared-path Yugabyte jobs
// reach, and the Makefile's rules, with $(CURDIR)/ removed so that variables
// holding a script's path expand to a path in the repo.
func yugabyteCoreJobTargets(t *testing.T) (map[string]*makeTarget, map[string]string, map[string]bool) {
	t.Helper()
	original := readRepoFile(t, "Makefile")
	makefile := strings.ReplaceAll(original, "$(CURDIR)/", "")
	targets, variables := parseMakeTargets(makefile), makeSimpleVariables(makefile)
	reached := map[string]bool{}
	for _, job := range ciYugabyteMatrixTargets(t, readCIWorkflow(t), original) {
		for name := range reachableMakeTargets(t, targets, job, variables) {
			reached[name] = true
		}
	}
	return targets, variables, reached
}

// The shared-path Yugabyte jobs run when a script they run changes. Scripts are
// found in the recipes and in each other, by path or by file name, so a mention
// in a comment counts too. A script named through a shell variable isn't found.
func TestYugabyteCIRunsForEveryScriptItsJobsRun(t *testing.T) {
	core := ciFilterPatterns(t, readCIWorkflow(t), "yugabyte_core")
	targets, variables, reached := yugabyteCoreJobTargets(t)

	found, err := filepath.Glob("../../../scripts/*.*")
	if err != nil || len(found) == 0 {
		t.Fatalf("no scripts found: %v", err)
	}
	scripts, queue := map[string]string{}, []string{}
	use := func(text, by string) {
		for _, name := range repoScriptReference.FindAllString(text, -1) {
			if info, statErr := os.Stat(filepath.Join("../../..", name)); statErr == nil && !info.IsDir() && scripts[name] == "" {
				scripts[name] = by
				queue = append(queue, name)
			} else if statErr == nil && info.IsDir() && scripts[name+"/changed"] == "" {
				scripts[name+"/changed"] = by
			}
		}
	}
	for name := range reached {
		target, _ := resolveMakeTarget(targets, name)
		for _, line := range target.recipe {
			expanded, _ := expandMakeSimpleVariable(variables, line.text)
			use(expanded, name)
		}
	}
	for len(queue) > 0 {
		script := queue[0]
		queue = queue[1:]
		content := readRepoFile(t, script)
		use(content, script)
		for _, other := range found {
			if base := filepath.Base(other); strings.Contains(content, base) {
				use("scripts/"+base, script)
			}
		}
	}
	for _, name := range []string{"scripts/run-labelled.sh", "scripts/run-yugabyte-contract-fixture.sh", "scripts/run-go-contract-test.sh"} {
		if scripts[name] == "" {
			t.Errorf("the jobs' recipes weren't followed to %s", name)
		}
	}
	for script, by := range scripts {
		if !ciFilterMatches(core, script) {
			t.Errorf("a change to %s doesn't start every Yugabyte contract: %s uses it", script, by)
		}
	}
}

// The role contracts apply the yugabyte role with ansible-playbook. They run
// when the role changes, or anything it or the playbook loads from the repo.
// That includes the image that installs the external collections. Files named
// without the collection's name, such as another role's path, aren't followed.
func TestYugabyteCIRunsForEverythingTheRoleContractsLoad(t *testing.T) {
	core := ciFilterPatterns(t, readCIWorkflow(t), "yugabyte_core")
	check := func(file, why string) {
		if !ciFilterMatches(core, file) {
			t.Errorf("a change to %s doesn't start the role contracts: %s", file, why)
		}
	}
	const collection = "ansible/collections/ansible_collections/frameworks/infra"

	contract := readRepoFile(t, "cli/pkg/provisioner/yugabyte_role_schema_engine_test.go")
	if !strings.Contains(contract, `"ANSIBLE_CONFIG="+filepath.Join(repo, "ansible", "ansible.cfg")`) {
		t.Fatal("the role contracts don't set ansible.cfg as their configuration")
	}
	check("ansible/ansible.cfg", "ansible-playbook reads its configuration from it")
	if words := makeVariableWords(readRepoFile(t, "Makefile"), "ANSIBLE_REQUIREMENTS_REL"); len(words) != 1 {
		t.Fatalf("ANSIBLE_REQUIREMENTS_REL is %v", words)
	} else {
		check("ansible/"+words[0], "it pins the external collections")
	}
	inputs := strings.Fields(makeSimpleVariables(readRepoFile(t, "Makefile"))["ANSIBLE_LINT_IMAGE_INPUTS"])
	if len(inputs) == 0 {
		t.Fatal("ANSIBLE_LINT_IMAGE_INPUTS names no files")
	}
	for _, file := range inputs {
		readRepoFile(t, file)
		check(file, "the image that installs the external collections is built from it")
	}
	for _, file := range []string{"galaxy.yml", "meta/runtime.yml"} {
		readRepoFile(t, collection+"/"+file)
		check(collection+"/"+file, "Ansible loads the collection with it")
	}
	// Plugins can import module_utils and load each other by short name.
	check(collection+"/plugins/module_utils/changed.py", "a plugin can import it")

	queue, seen := []string{}, map[string]bool{}
	resolve := func(text, by string) {
		for _, match := range infraCollectionName.FindAllStringSubmatch(text, -1) {
			name := match[1]
			if seen[name] {
				continue
			}
			seen[name] = true
			if info, err := os.Stat(filepath.Join("../../..", collection, "roles", name)); err == nil && info.IsDir() {
				check(collection+"/roles/"+name+"/tasks/changed.yml", by+" uses this role")
				queue = append(queue, collection+"/roles/"+name)
				continue
			}
			plugins, err := filepath.Glob(filepath.Join("../../..", collection, "plugins", "*", name+".py"))
			if err != nil || len(plugins) == 0 {
				t.Errorf("%s uses frameworks.infra.%s, which is neither a role nor a plugin", by, name)
			}
			for _, plugin := range plugins {
				relative, relErr := filepath.Rel("../../..", plugin)
				if relErr != nil {
					t.Fatal(relErr)
				}
				check(filepath.ToSlash(relative), by+" uses this plugin")
			}
		}
	}
	resolve(contract, "the role contract")
	if !seen["yugabyte"] {
		t.Fatal("the role contracts don't apply the yugabyte role")
	}
	for len(queue) > 0 {
		role := queue[0]
		queue = queue[1:]
		err := filepath.WalkDir(filepath.Join("../../..", role), func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == "molecule" {
					return filepath.SkipDir // Molecule scenarios aren't part of the role.
				}
				return nil
			}
			content, readErr := os.ReadFile(name)
			resolve(string(content), path.Base(role)+"'s "+entry.Name())
			return readErr
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !seen["yugabyte_migration_apply"] {
		t.Error("the yugabyte role wasn't followed to the module that applies migrations")
	}
}

// pkgYugabyteRun is one of pkg's Yugabyte runs that CI starts.
type pkgYugabyteRun struct {
	packages []string
	tag      string
	filters  []string
}

// pkgYugabyteRuns returns each of pkg's Yugabyte runs that CI starts, with the
// packages it tests, its build tag and the filters that start it.
func pkgYugabyteRuns(t *testing.T) map[string]pkgYugabyteRun {
	t.Helper()
	workflow := readCIWorkflow(t)
	targets, variables, core := yugabyteCoreJobTargets(t)
	runs := map[string]pkgYugabyteRun{}
	add := func(reached map[string]bool, filter string) {
		for _, unread := range unreadMakeTargets(targets, reached, variables) {
			t.Errorf("%s reaches a make target these tests don't follow: %s", filter, unread)
		}
		for name := range reached {
			target, _ := resolveMakeTarget(targets, name)
			for _, line := range target.recipe {
				if !strings.Contains(line.text, "$(CONTRACT_GO_TEST) pkg ") {
					if !anyContractModule.MatchString(line.text) && strings.Contains(line.text, "$(CONTRACT_GO_TEST)") {
						t.Errorf("%s: can't read which module it tests:%s", name, line.text)
					}
					continue
				}
				packages, err := contractTestPackages(line.text, "pkg")
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				if len(packages) == 0 {
					continue // It isn't a Yugabyte run.
				}
				match := contractCommand.FindStringSubmatch(line.text)[2:]
				match[0] = strings.TrimPrefix(match[0], "yugabyte/")
				run := runs[match[0]]
				run.filters = append(run.filters, filter)
				if tag := goBuildTag.FindStringSubmatch(match[1]); tag != nil {
					run.tag = tag[1]
				} else {
					t.Errorf("%s has no build tag", match[0])
				}
				run.packages = nil
				for _, directory := range packages {
					run.packages = append(run.packages, "pkg/"+directory)
				}
				runs[match[0]] = run
			}
		}
	}
	add(core, "yugabyte_core")
	steps := regexp.MustCompile(`if: needs\.changes\.outputs\.(yugabyte_\w+) == 'true'\n\s+run: make verify-yugabyte-service SERVICE=(\S+)\n`).FindAllStringSubmatch(workflow, -1)
	if len(steps) == 0 {
		t.Fatal("the Yugabyte service job has no steps")
	}
	for _, step := range steps {
		add(reachableMakeTargets(t, targets, "verify-yugabyte-"+step[2]+"-contracts", variables), step[1])
	}
	if !core["verify-datamigrate-schema-yugabyte"] {
		t.Error("the session-lock contract wasn't followed to data-migration-schema")
	}
	if len(runs) < 4 {
		t.Errorf("CI reaches only %d of pkg's Yugabyte runs", len(runs))
	}
	return runs
}

// pkg's Yugabyte contracts run when anything they build with changes, test-only
// imports and pkg's module files included. A change to core starts every run; a service's filter starts
// the runs its own step reaches.
func TestYugabyteCIRunsForPkgContracts(t *testing.T) {
	workflow := readCIWorkflow(t)
	core := ciFilterPatterns(t, workflow, "yugabyte_core")
	for _, file := range []string{"pkg/go.mod", "pkg/go.sum"} {
		if !ciFilterMatches(core, file) {
			t.Errorf("a change to %s doesn't start pkg's contracts", file)
		}
	}
	for name, run := range pkgYugabyteRuns(t) {
		var patterns []string
		for _, filter := range run.filters {
			patterns = append(patterns, ciFilterPatterns(t, workflow, filter)...)
		}
		for _, directory := range repoPackagesBuiltBy(t, run.tag, run.packages) {
			if !ciFilterMatches(patterns, directory+"/changed.go") {
				t.Errorf("a change to %s doesn't start its %s contract", directory, name)
			}
		}
	}
}

// unreadMakeTargets returns what reachableMakeTargets leaves out, without
// saying so, of the targets it reached: prerequisites and nested make calls
// whose target these tests can't work out. In a pattern rule's recipe, $* is
// the part of the target's name that % matched. A call that uses it isn't
// followed from there, so the target it names must be reached another way.
func unreadMakeTargets(targets map[string]*makeTarget, reached map[string]bool, variables map[string]string) []string {
	var unread []string
	for _, name := range sortedKeys(reached) {
		stem := ""
		switch stems := makePatternStems(targets, name); {
		case len(stems) > 1:
			// resolveMakeTarget returns any of them, so none of them is read.
			unread = append(unread, name+": more than one pattern rule makes it")
			continue
		case len(stems) == 1:
			stem = stems[0]
		}
		target, _ := resolveMakeTarget(targets, name)
		for _, prerequisite := range target.prereqs {
			if strings.Contains(prerequisite, "$") {
				unread = append(unread, name+": "+prerequisite)
			}
		}
		for _, line := range target.recipe {
			text, _ := expandMakeSimpleVariable(variables, line.text)
			calls := strings.Split(text, "$(MAKE)")
			for _, arguments := range calls[1:] {
				called := false
				for _, written := range strings.Fields(arguments) {
					field := written
					if stem != "" {
						field = strings.ReplaceAll(field, "$*", stem)
					}
					switch {
					case field == "-C" || field == "-f" || field == `\` || strings.ContainsAny(field, "$;|&"):
						unread = append(unread, name+": "+written)
						called = true
					case strings.HasPrefix(field, "-") || strings.Contains(field, "="):
						continue
					default:
						if called = true; !reached[field] {
							unread = append(unread, name+": "+written)
						}
						continue
					}
					break
				}
				if !called {
					unread = append(unread, name+": $(MAKE)")
				}
			}
			for _, part := range calls {
				for _, match := range otherMakeCall.FindAllStringSubmatch(part, -1) {
					unread = append(unread, name+": "+strings.TrimLeft(match[1], " \t;&|@("))
				}
			}
		}
	}
	return unread
}

// makePatternStems returns what % matched for each pattern rule that makes the
// target, and nothing when the target has a rule of its own.
func makePatternStems(targets map[string]*makeTarget, name string) []string {
	if targets[name] != nil {
		return nil
	}
	var stems []string
	for pattern := range targets {
		prefix, suffix, isPattern := strings.Cut(pattern, "%")
		if isPattern && len(name) > len(prefix)+len(suffix) && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) {
			stems = append(stems, strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix))
		}
	}
	return stems
}

func TestUnreadMakeTargetsReportsWhatIsNotFollowed(t *testing.T) {
	variables := map[string]string{"KNOWN": "other", "FIXTURE": "scripts/fixture.sh"}
	for makefile, want := range map[string]string{
		"start: other\n\t@$(MAKE) --no-print-directory -k -j1 other\nother:\n\t@echo ok\n": "",
		"start:\n\t@$(FIXTURE) $(MAKE) -k other X=1\nother:\n\t@echo ok\n":                 "",
		"start:\n\t@$(MAKE) $(KNOWN)\nother:\n\t@echo ok\n":                                "",
		"start:\n\t@$(MAKE) other-$*\nother-%:\n\t@echo ok\n":                              "start: other-$*",
		"run-%:\n\t@$(MAKE) other-$*\nother-b:\n\t@echo ok\n":                              "",
		"run-%:\n\t@$(MAKE) unreached-$*\nunreached-b:\n\t@echo ok\n":                      "run-b: unreached-$*",
		"run-%:\n\t@$(MAKE) missing-$*\n":                                                  "run-b: missing-$*",
		"run-%:\n\t@$(MAKE) other-$*-$(UNKNOWN)\n":                                         "run-b: other-$*-$(UNKNOWN)",
		"run-%:\n\t@$(MAKE) other-$*\nr%:\n\t@echo\nother-b:\n\t@echo ok\n":                "run-b: more than one pattern rule makes it",
		"start:\n\t@$(MAKE) unreached\nunreached:\n\t@echo ok\n":                           "start: unreached",
		"start:\n\t@$(MAKE) $(UNKNOWN)\n":                                                  "start: $(UNKNOWN)",
		"start:\n\t@$(MAKE) run-$$name\n":                                                  "start: run-$$name",
		"start:\n\t@$(MAKE) other; echo done\nother:\n\t@echo ok\n":                        "start: other;",
		"start:\n\t@$(MAKE) \\\n\t\tother\nother:\n\t@echo ok\n":                           "start: \\",
		"start:\n\t@${MAKE} other\nother:\n\t@echo ok\n":                                   "start: ${MAKE} other",
		"start:\n\t@cd x && make other\nother:\n\t@echo ok\n":                              "start: make other",
		"start:\n\t@$(MAKE) -C dir other\nother:\n\t@echo ok\n":                            "start: -C",
		"start:\n\t@$(MAKE)\n":                                                             "start: $(MAKE)",
		"start: $(UNKNOWN)\n\t@echo ok\n":                                                  "start: $(UNKNOWN)",
		"start: other\nother:\n\t@$(MAKE) $(UNKNOWN)\n":                                    "other: $(UNKNOWN)",
	} {
		targets := parseMakeTargets(makefile)
		reached := map[string]bool{"other-a": targets["other-%"] != nil, "run-b": targets["run-%"] != nil}
		for name := range targets {
			reached[name] = !strings.Contains(name, "%") && !strings.HasPrefix(name, "unreached")
		}
		for name, isReached := range reached {
			if !isReached {
				delete(reached, name)
			}
		}
		if got := strings.Join(unreadMakeTargets(targets, reached, variables), "\n"); got != want {
			t.Errorf("%q: reported %q, want %q", makefile, got, want)
		}
	}
}
