package provisioner

import (
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// makeTarget is one Makefile rule as the contract inventory tests read it: its prerequisites and recipe lines.
type makeTarget struct {
	prereqs []string
	recipe  []makeRecipeLine
	// variables is the Makefile's variable table, shared by every target, for the $(NAME) words its recipe passes to
	// a sub-make.
	variables makeVariables
}

// makeRecipeLine carries the `ifeq ($(VAR),value)` branch conditions around a recipe line. Conditions on variables
// the caller does not set, and ifdef/ifneq blocks, leave the line active.
type makeRecipeLine struct {
	text       string
	conditions []makeCondition
}

type makeCondition struct {
	variable string
	value    string
	equal    bool
}

func (l makeRecipeLine) activeFor(vars map[string]string) bool {
	for _, condition := range l.conditions {
		value, ok := vars[condition.variable]
		if ok && (value == condition.value) != condition.equal {
			return false
		}
	}
	return true
}

var (
	makeRuleLine        = regexp.MustCompile(`^([A-Za-z0-9_./%-]+):(?:[^=]|$)(.*)$`)
	makeSimpleVariable  = regexp.MustCompile(`^([A-Z0-9_]+) (:=|\+=) (.*)$`)
	makeConditionalLine = regexp.MustCompile(`^(ifeq|ifneq|ifdef|ifndef|else|endif)\b`)
	makeIfeqVariable    = regexp.MustCompile(`ifeq \(\$\(([A-Z_]+)\),([^)]*)\)$`)
	makeSubInvocation   = regexp.MustCompile(`\$\(MAKE\)((?:\s+\S+)+)`)
	// The module argument is a word, or the first word of the MC_<label> contract definition the
	// migration-contract/% pattern rule reads.
	contractProfileEmit = regexp.MustCompile(`\$\(CONTRACT_GO_TEST\)\s+(?:\$\(firstword \$\((MC_[^)\s]+)\)\)|\S+)\s+(postgres|clickhouse|valkey|yugabyte)/([a-z0-9-]+)\s`)
	ciMakeCommand       = regexp.MustCompile(`(?m)^\s+run: make ([a-z0-9-]+)((?:[ \t]+[A-Z_]+=[a-z0-9-]+)*)[ \t]*$`)
	// schemaUnitTarget names one Yugabyte schema contract group for one database; the verify-schema-yugabyte-unit-%
	// pattern rule runs it.
	schemaUnitTarget = regexp.MustCompile(`^verify-schema-yugabyte-unit-([a-z]+)-(compat|completion|preflight)$`)
)

var makeVariableReference = regexp.MustCompile(`\$\(([A-Z0-9_]+)\)`)

// expandMakeSimpleVariable returns value with every $(NAME) reference to a variable in variables replaced by its
// words, and false when value still holds any other reference.
func expandMakeSimpleVariable(variables map[string]string, value string) (string, bool) {
	expanded := makeVariableReference.ReplaceAllStringFunc(value, func(reference string) string {
		if words, known := variables[makeVariableReference.FindStringSubmatch(reference)[1]]; known {
			return words
		}
		return reference
	})
	return expanded, !strings.Contains(expanded, "$")
}

// makeSimpleVariables returns every simple (:=) variable whose value is a word list, once the references it makes to
// such variables defined before it are expanded, with the words later += lines append.
func makeSimpleVariables(makefile string) map[string]string {
	variables := map[string]string{}
	for _, line := range strings.Split(makefile, "\n") {
		trackMakeSimpleVariable(variables, line)
	}
	return variables
}

// trackMakeSimpleVariable applies one := line, or one += line to a simple variable already in variables.
func trackMakeSimpleVariable(variables map[string]string, line string) {
	match := makeSimpleVariable.FindStringSubmatch(line)
	if match == nil {
		return
	}
	value, ok := expandMakeSimpleVariable(variables, match[3])
	if !ok {
		return
	}
	if match[2] == ":=" {
		variables[match[1]] = value
	} else if current, simple := variables[match[1]]; simple {
		variables[match[1]] = strings.TrimSpace(current + " " + value)
	}
}

// makeVariables maps each Makefile variable to its value: expanded for a simple (:=) variable where that was
// possible at its definition, otherwise as written.
type makeVariables map[string]string

var (
	makeVariableAssignment = regexp.MustCompile(`^([A-Za-z0-9_./-]+) *(:=|\?=|\+=|=) *(.*)$`)
	makeAnyVariableRef     = regexp.MustCompile(`\$\(([A-Za-z0-9_./-]+)\)`)
	makeAddprefixCall      = regexp.MustCompile(`\$\(addprefix ([^,$()]*),\$\(([A-Za-z0-9_./-]+)\)\)`)
)

// parseMakeVariables reads every variable assignment (=, :=, ?= and +=) outside recipes and define blocks, with
// backslash continuations joined. Conditionals are not evaluated: the last assignment wins.
func parseMakeVariables(makefile string) makeVariables {
	variables := makeVariables{}
	simple := map[string]bool{}
	expandNow := func(value string) string {
		if expanded, ok := variables.expand(value, 0); ok {
			return expanded
		}
		return value
	}
	inDefine := false
	lines := strings.Split(makefile, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "\t") {
			continue
		}
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, `\`) + " " + strings.TrimSpace(lines[i])
		}
		switch {
		case strings.HasPrefix(line, "define "):
			inDefine = true
			continue
		case strings.HasPrefix(line, "endef"):
			inDefine = false
			continue
		case inDefine:
			continue
		}
		match := makeVariableAssignment.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		name, operator, value := match[1], match[2], strings.TrimSpace(match[3])
		switch operator {
		case ":=":
			variables[name], simple[name] = expandNow(value), true
		case "?=":
			if _, defined := variables[name]; !defined {
				variables[name] = value
			}
		case "+=":
			if simple[name] {
				value = expandNow(value)
			}
			variables[name] = strings.TrimSpace(variables[name] + " " + value)
		default:
			variables[name], simple[name] = value, false
		}
	}
	return variables
}

// expand replaces the $(NAME) and $(addprefix prefix,$(NAME)) references in value with the words they stand for, and
// returns false when the result still holds a reference it cannot expand.
func (v makeVariables) expand(value string, depth int) (string, bool) {
	if depth > 32 {
		return value, false
	}
	ok := true
	value = makeAddprefixCall.ReplaceAllStringFunc(value, func(call string) string {
		match := makeAddprefixCall.FindStringSubmatch(call)
		words, known := v.wordsAt(match[2], depth+1)
		if !known {
			ok = false
			return call
		}
		for i := range words {
			words[i] = match[1] + words[i]
		}
		return strings.Join(words, " ")
	})
	value = makeAnyVariableRef.ReplaceAllStringFunc(value, func(reference string) string {
		words, known := v.wordsAt(makeAnyVariableRef.FindStringSubmatch(reference)[1], depth+1)
		if !known {
			ok = false
			return reference
		}
		return strings.Join(words, " ")
	})
	return value, ok && !strings.Contains(value, "$")
}

// words returns the words of variable name, and false when it is undefined or holds a reference expand cannot follow.
func (v makeVariables) words(name string) ([]string, bool) {
	return v.wordsAt(name, 0)
}

func (v makeVariables) wordsAt(name string, depth int) ([]string, bool) {
	value, defined := v[name]
	if !defined {
		return nil, false
	}
	expanded, ok := v.expand(value, depth)
	if !ok {
		return nil, false
	}
	return strings.Fields(expanded), true
}

// parseMakeTargets reads every rule, including pattern rules. A prerequisite that names a simple (:=) variable defined
// earlier with a word list, directly or through other such variables, is expanded to those words.
func parseMakeTargets(makefile string) map[string]*makeTarget {
	targets := map[string]*makeTarget{}
	variables := map[string]string{}
	var current *makeTarget
	// Each frame holds one if/else chain: the conditions of its current branch.
	var frames [][]makeCondition
	for _, line := range strings.Split(makefile, "\n") {
		trackMakeSimpleVariable(variables, line)
		switch {
		case strings.HasPrefix(line, "\t"):
			if current != nil {
				var conditions []makeCondition
				for _, frame := range frames {
					conditions = append(conditions, frame...)
				}
				current.recipe = append(current.recipe, makeRecipeLine{text: line, conditions: conditions})
			}
			continue
		case makeConditionalLine.MatchString(line):
			frames = applyMakeConditional(frames, line)
			continue
		}
		current = nil
		match := makeRuleLine.FindStringSubmatch(line)
		if match == nil || strings.HasPrefix(line, ".") {
			continue
		}
		target := targets[match[1]]
		if target == nil {
			target = &makeTarget{}
			targets[match[1]] = target
		}
		for _, prereq := range strings.Fields(strings.TrimPrefix(line, match[1]+":")) {
			if name, ok := strings.CutPrefix(prereq, "$("); ok {
				if value, known := variables[strings.TrimSuffix(name, ")")]; known {
					target.prereqs = append(target.prereqs, strings.Fields(value)...)
					continue
				}
			}
			target.prereqs = append(target.prereqs, prereq)
		}
		current = target
	}
	table := parseMakeVariables(makefile)
	for _, target := range targets {
		target.variables = table
	}
	return targets
}

// applyMakeConditional advances the if/else frames for one conditional directive line.
func applyMakeConditional(frames [][]makeCondition, line string) [][]makeCondition {
	positive := func(directive string) []makeCondition {
		if match := makeIfeqVariable.FindStringSubmatch(strings.TrimSpace(directive)); match != nil {
			return []makeCondition{{variable: match[1], value: match[2], equal: true}}
		}
		return nil
	}
	negatedChain := func(frame []makeCondition) []makeCondition {
		var negated []makeCondition
		for _, condition := range frame {
			if condition.equal {
				negated = append(negated, makeCondition{variable: condition.variable, value: condition.value})
			} else {
				negated = append(negated, condition)
			}
		}
		return negated
	}
	switch {
	case strings.HasPrefix(line, "endif"):
		if len(frames) > 0 {
			frames = frames[:len(frames)-1]
		}
	case strings.HasPrefix(line, "else"):
		if len(frames) == 0 {
			return frames
		}
		top := negatedChain(frames[len(frames)-1])
		frames[len(frames)-1] = append(top, positive(strings.TrimPrefix(line, "else"))...)
	default:
		frames = append(frames, positive(line))
	}
	return frames
}

// resolveMakeTarget returns the rule for name: its explicit rule, or else the pattern rule whose % matches it.
func resolveMakeTarget(targets map[string]*makeTarget, name string) (*makeTarget, bool) {
	if target, ok := targets[name]; ok {
		return target, true
	}
	for pattern, target := range targets {
		prefix, suffix, isPattern := strings.Cut(pattern, "%")
		if isPattern && len(name) > len(prefix)+len(suffix) && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) {
			return target, true
		}
	}
	return nil, false
}

func makeRecipeWithStem(targets map[string]*makeTarget, name string, recipe []makeRecipeLine) []makeRecipeLine {
	stems := makePatternStems(targets, name)
	if len(stems) != 1 {
		return recipe
	}
	resolved := slices.Clone(recipe)
	for i := range resolved {
		resolved[i].text = strings.ReplaceAll(resolved[i].text, "$*", stems[0])
	}
	return resolved
}

// reachableMakeTargets follows prerequisites and $(MAKE) sub-invocations from root. vars substitutes $(NAME)
// references in sub-invocation target names; a name that is then one $(NAME) reference expands to that Makefile
// variable's words, as the Makefile defines them (a NAME=value the sub-make is given is not applied). Any other name
// that still holds a variable is not followed, and neither is a prerequisite that names a variable parseMakeTargets
// could not expand.
func reachableMakeTargets(t *testing.T, targets map[string]*makeTarget, root string, vars map[string]string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	queue := []string{root}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] || strings.Contains(name, "$") {
			continue
		}
		target, ok := resolveMakeTarget(targets, name)
		if !ok {
			t.Errorf("Makefile target %q (reached from %q) not found", name, root)
			continue
		}
		seen[name] = true
		queue = append(queue, target.prereqs...)
		for _, line := range makeRecipeWithStem(targets, name, target.recipe) {
			if !line.activeFor(vars) {
				continue
			}
			for _, invocation := range makeSubInvocation.FindAllStringSubmatch(line.text, -1) {
				for _, field := range strings.Fields(invocation[1]) {
					if strings.HasPrefix(field, "-") || strings.Contains(field, "=") || field == `\` {
						continue
					}
					for name, value := range vars {
						field = strings.ReplaceAll(field, "$("+name+")", value)
					}
					if strings.ContainsAny(field, ";|&") {
						continue
					}
					if !strings.Contains(field, "$") {
						queue = append(queue, field)
						continue
					}
					// A word that is one Makefile variable, such as the contract list the shared-server wrapper
					// passes on, names every target of that variable's own value.
					if reference := makeAnyVariableRef.FindStringSubmatch(field); reference != nil && reference[0] == field {
						words, _ := target.variables.words(reference[1])
						for _, word := range words {
							if !strings.HasPrefix(word, "-") && !strings.Contains(word, "=") {
								queue = append(queue, word)
							}
						}
					}
				}
			}
		}
	}
	return seen
}

// emittedContractProfiles lists "<engine>/<profile>" coverage paths the reached targets write through
// run-go-contract-test.sh. Schema unit rules derive their profile path from the database and contract group.
func emittedContractProfiles(targets map[string]*makeTarget, reached map[string]bool) map[string]bool {
	profiles := map[string]bool{}
	for name := range reached {
		target, _ := resolveMakeTarget(targets, name)
		recipe := ""
		for _, recipeLine := range makeRecipeWithStem(targets, name, target.recipe) {
			recipe += recipeLine.text + "\n"
			for _, match := range contractProfileEmit.FindAllStringSubmatch(recipeLine.text, -1) {
				// migration-contract/<label> stops with an error when MC_<label> is not defined.
				if match[1] != "" {
					if strings.TrimSpace(target.variables[match[1]]) == "" {
						continue
					}
				}
				profiles[match[2]+"/"+match[3]] = true
			}
		}
		if unit := schemaUnitTarget.FindStringSubmatch(name); unit != nil {
			database, group := unit[1], unit[2]
			assignment, profile := `coverage="schema-$$database"`, "yugabyte/schema-"+database
			if group != "compat" {
				assignment, profile = `coverage="schema-$$database-`+group+`"`, profile+"-"+group
			}
			if strings.Contains(recipe, group+") ") && strings.Contains(recipe, assignment) {
				profiles[profile] = true
			}
		}
	}
	return profiles
}

func makeVariableWords(makefile, name string) []string {
	for _, line := range strings.Split(makefile, "\n") {
		if value, ok := strings.CutPrefix(line, name+" := "); ok {
			return strings.Fields(value)
		}
	}
	return nil
}

func ciJob(t *testing.T, workflow, job, next string) string {
	t.Helper()
	start := strings.Index(workflow, "\n  "+job+":\n")
	if start < 0 {
		t.Fatalf("CI job %s not found", job)
	}
	end := strings.Index(workflow[start:], "\n  "+next+":\n")
	if end < 0 {
		t.Fatalf("CI job %s terminator %s not found", job, next)
	}
	return workflow[start : start+end]
}

// ciContractProfiles walks every `run: make <target> [VAR=value]` step of a CI job and returns the contract
// coverage profiles those targets write.
func ciContractProfiles(t *testing.T, makefile, job string) map[string]bool {
	t.Helper()
	commands := ciMakeCommand.FindAllStringSubmatch(job, -1)
	if len(commands) == 0 {
		t.Fatal("CI job runs no make targets")
	}
	invocations := make([]ciMakeInvocation, 0, len(commands))
	for _, command := range commands {
		vars := map[string]string{}
		for _, assignment := range strings.Fields(command[2]) {
			name, value, _ := strings.Cut(assignment, "=")
			vars[name] = value
		}
		invocations = append(invocations, ciMakeInvocation{target: command[1], vars: vars})
	}
	return makeContractProfiles(t, makefile, invocations)
}

// ciMakeInvocation is one `make <target> [VAR=value]` a CI step runs.
type ciMakeInvocation struct {
	target string
	vars   map[string]string
}

// makeContractProfiles returns the contract coverage profiles the targets the invocations reach write.
func makeContractProfiles(t *testing.T, makefile string, invocations []ciMakeInvocation) map[string]bool {
	t.Helper()
	targets := parseMakeTargets(makefile)
	reached := map[string]bool{}
	for _, invocation := range invocations {
		for name := range reachableMakeTargets(t, targets, invocation.target, invocation.vars) {
			reached[name] = true
		}
	}
	return emittedContractProfiles(targets, reached)
}

// ciYugabyteMatrixTargets returns the Make targets the database-yugabyte CI job runs, one matrix job each: the
// YUGABYTE_CI_JOBS words the changes job lists through `make yugabyte-ci-matrix`. It fails unless the workflow wires
// the matrix from that listing and each matrix job runs its target.
func ciYugabyteMatrixTargets(t *testing.T, workflow, makefile string) []string {
	t.Helper()
	changes := ciJob(t, workflow, "changes", "go-build")
	if !strings.Contains(changes, "yugabyte_matrix: ${{ steps.yugabyte_matrix.outputs.matrix }}") ||
		!strings.Contains(changes, `run: echo "matrix=$(make --no-print-directory -s yugabyte-ci-matrix)" >> "$GITHUB_OUTPUT"`) {
		t.Fatal("changes CI job must publish the yugabyte-ci-matrix listing as its yugabyte_matrix output")
	}
	job := ciJob(t, workflow, "database-yugabyte", "database-yugabyte-services")
	if !strings.Contains(job, "matrix: ${{ fromJSON(needs.changes.outputs.yugabyte_matrix) }}") ||
		!strings.Contains(job, "run: make ${{ matrix.target }}\n") {
		t.Fatal("database-yugabyte CI job must run one matrix job per yugabyte-ci-matrix target")
	}
	matrix, ok := parseMakeTargets(makefile)["yugabyte-ci-matrix"]
	if !ok || len(matrix.recipe) != 1 || !strings.Contains(matrix.recipe[0].text, "$(YUGABYTE_CI_JOBS)") {
		t.Fatal("yugabyte-ci-matrix must list YUGABYTE_CI_JOBS")
	}
	jobs := strings.Fields(makeSimpleVariables(makefile)["YUGABYTE_CI_JOBS"])
	if len(jobs) == 0 {
		t.Fatal("YUGABYTE_CI_JOBS names no targets")
	}
	return jobs
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ciMigrationMatrixTargets returns the Make targets the migration-release-state CI job runs, one matrix job each: the
// MIGRATION_RELEASE_STATE_CI_JOBS words the changes job lists through `make migration-release-state-ci-matrix`.
func ciMigrationMatrixTargets(t *testing.T, workflow, makefile string) []string {
	t.Helper()
	changes := ciJob(t, workflow, "changes", "go-build")
	if !strings.Contains(changes, "migration_matrix: ${{ steps.migration_matrix.outputs.matrix }}") ||
		!strings.Contains(changes, `run: echo "matrix=$(make --no-print-directory -s migration-release-state-ci-matrix)" >> "$GITHUB_OUTPUT"`) {
		t.Fatal("changes CI job must publish the migration-release-state-ci-matrix listing as its migration_matrix output")
	}
	job := ciJob(t, workflow, "migration-release-state", "database-yugabyte")
	if !strings.Contains(job, "matrix: ${{ fromJSON(needs.changes.outputs.migration_matrix) }}") ||
		!strings.Contains(job, "run: make ${{ matrix.target }}\n") {
		t.Fatal("migration-release-state CI job must run one matrix job per migration-release-state-ci-matrix target")
	}
	matrix, ok := parseMakeTargets(makefile)["migration-release-state-ci-matrix"]
	if !ok || len(matrix.recipe) != 1 || !strings.Contains(matrix.recipe[0].text, "$(MIGRATION_RELEASE_STATE_CI_JOBS)") {
		t.Fatal("migration-release-state-ci-matrix must list MIGRATION_RELEASE_STATE_CI_JOBS")
	}
	jobs := strings.Fields(makeSimpleVariables(makefile)["MIGRATION_RELEASE_STATE_CI_JOBS"])
	if len(jobs) == 0 {
		t.Fatal("MIGRATION_RELEASE_STATE_CI_JOBS names no targets")
	}
	return jobs
}

// The matrix jobs together run every target the verify-prepush stage runs on one machine, so neither runs a check the
// other misses.
func TestMigrationReleaseStateCIMatrixRunsThePrepushStage(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	targets := parseMakeTargets(makefile)
	matrix := map[string]bool{}
	for _, job := range ciMigrationMatrixTargets(t, readRepoFile(t, ".github/workflows/ci.yml"), makefile) {
		for name := range reachableMakeTargets(t, targets, job, nil) {
			matrix[name] = true
		}
	}
	prepush := reachableMakeTargets(t, targets, "verify-migration-release-state", nil)
	for name := range prepush {
		if name != "verify-migration-release-state" && !matrix[name] {
			t.Errorf("verify-migration-release-state runs %s, which no migration-release-state CI job runs", name)
		}
	}
	for name := range matrix {
		// The release checks are the lines verify-migration-release-state runs itself, and a shard wrapper only runs
		// verify-schema-migrations-core on its shard (TestMigrationContractCIShardsPartitionTheContracts).
		if name != "verify-migration-release-checks" && !migrationContractCIShard.MatchString(name) && !prepush[name] {
			t.Errorf("a migration-release-state CI job runs %s, which verify-migration-release-state does not", name)
		}
	}
}

var migrationContractCIShard = regexp.MustCompile(`^verify-schema-migrations-core-shard-([0-9]+)-of-([0-9]+)$`)

// The CI shard jobs together run every migration contract exactly once: their targets are shards 1..n of one n, and
// the lists make prints for them are disjoint and add up to MIGRATION_CONTRACT_TARGETS.
func TestMigrationContractCIShardsPartitionTheContracts(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	targets := parseMakeTargets(makefile)
	wrapper, ok := targets["verify-schema-migrations-core-shard-%"]
	if !ok || len(wrapper.recipe) != 1 ||
		wrapper.recipe[0].text != "\t@$(MAKE) --no-print-directory verify-schema-migrations-core MIGRATION_CONTRACTS_RUN='$(MIGRATION_CONTRACT_SHARD_RUN)'" {
		t.Fatal("verify-schema-migrations-core-shard-% must only run verify-schema-migrations-core on MIGRATION_CONTRACT_SHARD_RUN")
	}
	// The wrapper and migration-contract-shard, which this test runs, select a shard through the same function.
	printer, ok := targets["migration-contract-shard"]
	if wrapper.variables["MIGRATION_CONTRACT_SHARD_RUN"] != "$(call migration-contract-shard-targets,$(subst -of-,/,$*))" ||
		!ok || len(printer.recipe) != 1 || printer.recipe[0].text != "\t@printf '%s\\n' $(call migration-contract-shard-targets,$(SHARD))" {
		t.Fatal("the shard wrapper and migration-contract-shard must both select through migration-contract-shard-targets")
	}
	all, ok := wrapper.variables.words("MIGRATION_CONTRACT_TARGETS")
	if !ok || len(all) == 0 {
		t.Fatal("MIGRATION_CONTRACT_TARGETS names no targets")
	}
	shards := map[int]bool{}
	count := 0
	for _, job := range ciMigrationMatrixTargets(t, readRepoFile(t, ".github/workflows/ci.yml"), makefile) {
		match := migrationContractCIShard.FindStringSubmatch(job)
		if match == nil {
			continue
		}
		index, _ := strconv.Atoi(match[1])
		total, _ := strconv.Atoi(match[2])
		if count != 0 && total != count {
			t.Fatalf("CI shard %s splits the contracts %d ways, another shard %d ways", job, total, count)
		}
		count = total
		shards[index] = true
	}
	if count == 0 {
		t.Fatal("no migration-release-state CI job runs a verify-schema-migrations-core shard")
	}
	runs := map[string]int{}
	for index := 1; index <= count; index++ {
		if !shards[index] {
			t.Errorf("no CI job runs migration contract shard %d of %d", index, count)
			continue
		}
		cmd := exec.CommandContext(t.Context(), "make", "-s", "--no-print-directory", "migration-contract-shard", fmt.Sprintf("SHARD=%d/%d", index, count))
		cmd.Dir = "../../.."
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("make migration-contract-shard SHARD=%d/%d: %v", index, count, err)
		}
		if len(strings.Fields(string(out))) == 0 {
			t.Errorf("migration contract shard %d of %d is empty", index, count)
		}
		for _, name := range strings.Fields(string(out)) {
			runs[name]++
		}
	}
	for _, name := range all {
		if runs[name] != 1 {
			t.Errorf("the CI shards run %s %d times, want once", name, runs[name])
		}
		delete(runs, name)
	}
	for name := range runs {
		t.Errorf("a CI shard runs %s, which MIGRATION_CONTRACT_TARGETS does not list", name)
	}
}

func TestDatabaseContractCIJobUploadsEveryProfileItWrites(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	workflow := readRepoFile(t, ".github/workflows/ci.yml")
	job := ciJob(t, workflow, "migration-release-state", "database-yugabyte")
	var matrix []ciMakeInvocation
	for _, target := range ciMigrationMatrixTargets(t, workflow, makefile) {
		matrix = append(matrix, ciMakeInvocation{target: target})
	}
	profiles := makeContractProfiles(t, makefile, matrix)
	for _, engine := range []string{"postgres", "clickhouse", "valkey"} {
		found := false
		for _, profile := range sortedKeys(profiles) {
			if !strings.HasPrefix(profile, engine+"/") {
				continue
			}
			found = true
			if !strings.Contains(job, "coverage/contracts/"+profile+".out") {
				t.Errorf("migration-release-state writes %s contract profile %q but does not upload it to Codecov", engine, profile)
			}
		}
		if !found {
			t.Errorf("migration-release-state writes no %s contract profiles", engine)
		}
	}
	for _, profile := range []string{"postgres/cli-backup-restore", "clickhouse/cli-backup-restore", "postgres/quartermaster-capabilities", "postgres/bosun"} {
		if !profiles[profile] {
			t.Errorf("migration-release-state no longer runs the %q contract", profile)
		}
	}
}
