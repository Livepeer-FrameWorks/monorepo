package provisioner

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/gitops"
)

// node_tuning runs in its own cross-version CI job on several Ubuntu images,
// so it is in neither role list.
var crossVersionMoleculeRoles = []string{"node_tuning"}

// Every role with a molecule default scenario runs in CI and in
// make ansible-molecule-all, and neither list names a role without one.
func TestAnsibleMoleculeRoleListsMatchScenarios(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve source path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	scenarios, err := filepath.Glob(filepath.Join(root, "ansible/collections/ansible_collections/frameworks/infra/roles/*/molecule/default/molecule.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, scenario := range scenarios {
		role := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(scenario))))
		if !slices.Contains(crossVersionMoleculeRoles, role) {
			want = append(want, role)
		}
	}
	slices.Sort(want)
	if len(want) == 0 {
		t.Fatal("found no molecule scenarios")
	}

	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^ANSIBLE_MOLECULE_ROLES := (.*)$`).FindSubmatch(makefile)
	if line == nil {
		t.Fatal("Makefile defines no ANSIBLE_MOLECULE_ROLES")
	}
	makeRoles := strings.Fields(string(line[1]))
	slices.Sort(makeRoles)
	if !slices.Equal(makeRoles, want) {
		t.Errorf("Makefile ANSIBLE_MOLECULE_ROLES = %v, want the roles with a molecule default scenario %v", makeRoles, want)
	}

	workflow, err := os.ReadFile(filepath.Join(root, ".github/workflows/ansible.yml"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?m)^  molecule:\n(?:.*\n)*?        role:\n((?:          - [^\n]*\n)+)`).FindSubmatch(workflow)
	if block == nil {
		t.Fatal("ansible.yml has no molecule job role matrix")
	}
	var ciRoles []string
	for _, item := range strings.Split(strings.TrimSpace(string(block[1])), "\n") {
		ciRoles = append(ciRoles, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item), "- ")))
	}
	slices.Sort(ciRoles)
	if !slices.Equal(ciRoles, want) {
		t.Errorf("ansible.yml molecule matrix = %v, want the roles with a molecule default scenario %v", ciRoles, want)
	}
}

// moleculeArtifactLookup matches a molecule.yml variable read from the
// environment with an empty default: the scenario skips its artifact cases
// when the variable is unset.
var moleculeArtifactLookup = regexp.MustCompile(`lookup\('(?:ansible\.builtin\.)?env', '([A-Z0-9_]+_(?:ARTIFACT_URL|ARTIFACT_CHECKSUM|RUNTIME_PACKAGES|RUNTIME_PACKAGE_MANAGER))'\)\s*\|\s*default\('(?:\[\])?'`)

// A scenario that installs a released MistServer tarball also installs the
// host packages the release names for that tarball, as edge provisioning
// does; the role's own default list is not what production installs.
func TestMoleculeMistServerScenariosTakeTheReleaseRuntimePackages(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve source path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	scenarios, err := filepath.Glob(filepath.Join(root, "ansible/collections/ansible_collections/frameworks/infra/roles/*/molecule/default/molecule.yml"))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, scenario := range scenarios {
		content, readErr := os.ReadFile(scenario)
		if readErr != nil {
			t.Fatal(readErr)
		}
		role := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(scenario))))
		var reads []string
		for _, match := range moleculeArtifactLookup.FindAllSubmatch(content, -1) {
			reads = append(reads, string(match[1]))
		}
		for _, name := range reads {
			prefix, isMist := strings.CutSuffix(name, "MISTSERVER_ARTIFACT_URL")
			if !isMist {
				continue
			}
			found++
			for _, want := range []string{prefix + "MISTSERVER_RUNTIME_PACKAGES", prefix + "MISTSERVER_RUNTIME_PACKAGE_MANAGER"} {
				if !slices.Contains(reads, want) {
					t.Errorf("role %s installs a released MistServer from %s but does not read %s", role, name, want)
				}
			}
		}
	}
	if found < 2 {
		t.Fatalf("found %d scenarios reading a MistServer artifact; want the mistserver and edge scenarios", found)
	}
}

// A role whose Molecule scenario reads its artifacts from the environment gets
// every one of them from the CI job: .github/molecule-release-artifacts.yaml
// names a released artifact for each, and the molecule job exports them
// before it runs the scenario. Otherwise the artifact cases skip in CI.
func TestCIMoleculeJobSetsEveryArtifactVariable(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve source path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../.."))
	scenarios, err := filepath.Glob(filepath.Join(root, "ansible/collections/ansible_collections/frameworks/infra/roles/*/molecule/default/molecule.yml"))
	if err != nil {
		t.Fatal(err)
	}
	need := map[string][]string{}
	for _, scenario := range scenarios {
		content, readErr := os.ReadFile(scenario)
		if readErr != nil {
			t.Fatal(readErr)
		}
		role := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(scenario))))
		for _, match := range moleculeArtifactLookup.FindAllSubmatch(content, -1) {
			need[role] = append(need[role], string(match[1]))
		}
	}
	if len(need["helmsman"]) == 0 || len(need["edge"]) == 0 {
		t.Fatalf("found no artifact variables for helmsman or edge in %v; the lookup pattern no longer matches", need)
	}

	roles := make([]string, 0, len(need))
	for role := range need {
		roles = append(roles, role)
	}
	slices.Sort(roles)
	for _, role := range roles {
		set := MoleculeArtifactVariables(role)
		for _, name := range need[role] {
			if !slices.Contains(set, name) {
				t.Errorf("role %s: molecule.yml reads %s, which frameworks molecule-artifacts does not set", role, name)
			}
		}
	}

	workflow, err := os.ReadFile(filepath.Join(root, ".github/workflows/ansible.yml"))
	if err != nil {
		t.Fatal(err)
	}
	job := regexp.MustCompile(`(?ms)^  molecule:\n(.*?)^  [a-z-]+:\n`).FindSubmatch(workflow)
	if job == nil {
		t.Fatal("ansible.yml has no molecule job")
	}
	resolve := strings.Index(string(job[1]), `go run . molecule-artifacts "${{ matrix.role }}" >> "$GITHUB_ENV"`)
	run := strings.Index(string(job[1]), "molecule test -s default")
	if resolve < 0 || run < 0 || resolve > run {
		t.Error("the molecule job must export the role's released artifacts to $GITHUB_ENV before it runs molecule test")
	}

	// make ansible-molecule-run (which ansible-molecule and
	// ansible-molecule-all run) hands molecule the same variables.
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	target := regexp.MustCompile(`(?ms)^ansible-molecule-run:\n(.*?)\n\n`).FindSubmatch(makefile)
	if target == nil {
		t.Fatal("Makefile has no ansible-molecule-run target")
	}
	recipe := string(target[1])
	resolve = strings.Index(recipe, "go run . molecule-artifacts $(ROLE)")
	run = strings.Index(recipe, "env $$artifacts $(ANSIBLE_MOLECULE_ENV) molecule test -s default")
	if resolve < 0 || run < 0 || resolve > run {
		t.Errorf("make ansible-molecule-run must pass the role's released artifacts to molecule test:\n%s", recipe)
	}
}

// The Molecule artifacts come from the newest published release whose
// version the release catalog declares: the candidate channel (every release
// tag, release candidates included), then stable, then each catalog version
// newest first. A published release newer than the catalog is not used.
func TestMoleculeReleaseFollowsTheCatalog(t *testing.T) {
	catalog := []releases.Release{{Version: "v0.3.16"}, {Version: "v0.3.17"}, {Version: "v0.3.18"}}
	published := func(pointers map[string]string, pinned ...string) func(channel, version string) (*gitops.Manifest, error) {
		return func(channel, version string) (*gitops.Manifest, error) {
			if version == "latest" {
				if v, ok := pointers[channel]; ok {
					return &gitops.Manifest{PlatformVersion: v}, nil
				}
			} else if slices.Contains(pinned, version) {
				return &gitops.Manifest{PlatformVersion: version}, nil
			}
			return nil, errors.New("not published")
		}
	}
	for _, c := range []struct {
		name  string
		fetch func(channel, version string) (*gitops.Manifest, error)
		want  string
	}{
		{"release candidate of the pending version", published(map[string]string{"candidate": "v0.3.18-rc1", "stable": "v0.3.17"}), "v0.3.18-rc1"},
		{"stable after the pending version shipped", published(map[string]string{"candidate": "v0.3.18", "stable": "v0.3.18"}), "v0.3.18"},
		{"candidate newer than the catalog", published(map[string]string{"candidate": "v0.3.19-rc1", "stable": "v0.3.17"}), "v0.3.17"},
		{"both channels newer than the catalog", published(map[string]string{"candidate": "v0.3.19-rc1", "stable": "v0.3.19"}, "v0.3.17", "v0.3.16"), "v0.3.17"},
	} {
		got, err := SelectMoleculeRelease(c.fetch, catalog)
		if err != nil || got.PlatformVersion != c.want {
			t.Errorf("%s: release = %v, %v; want %s", c.name, got, err, c.want)
		}
	}
	if _, err := SelectMoleculeRelease(published(nil), catalog); err == nil {
		t.Error("no published release of a catalog version must be an error")
	}

	// The embedded catalog: a release candidate of its newest version is chosen.
	embedded := releases.Catalog()
	newest := embedded[len(embedded)-1].Version
	for _, r := range embedded {
		if releases.CompareSemver(r.Version, newest) > 0 {
			newest = r.Version
		}
	}
	got, err := SelectMoleculeRelease(published(map[string]string{"candidate": newest + "-rc1"}), embedded)
	if err != nil || got.PlatformVersion != newest+"-rc1" {
		t.Errorf("embedded catalog: release = %v, %v; want %s-rc1", got, err, newest)
	}
}
