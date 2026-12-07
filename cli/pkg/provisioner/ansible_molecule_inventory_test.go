package provisioner

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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
var moleculeArtifactLookup = regexp.MustCompile(`lookup\('(?:ansible\.builtin\.)?env', '([A-Z0-9_]+_ARTIFACT_(?:URL|CHECKSUM))'\)\s*\|\s*default\(''`)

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

	set, err := loadMoleculeReleaseArtifacts(filepath.Join(root, ".github/molecule-release-artifacts.yaml"))
	if err != nil {
		t.Fatalf("read the CI Molecule artifact map: %v", err)
	}
	roles := make([]string, 0, len(need))
	for role := range need {
		roles = append(roles, role)
	}
	slices.Sort(roles)
	for _, role := range roles {
		for _, name := range need[role] {
			if !slices.Contains(set[role], name) {
				t.Errorf("role %s: molecule.yml reads %s, which the CI molecule job does not set", role, name)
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
	resolve := strings.Index(string(job[1]), `scripts/molecule-release-artifacts.py .github/molecule-release-artifacts.yaml "${{ matrix.role }}" >> "$GITHUB_ENV"`)
	run := strings.Index(string(job[1]), "molecule test -s default")
	if resolve < 0 || run < 0 || resolve > run {
		t.Error("the molecule job must export the role's released artifacts to $GITHUB_ENV before it runs molecule test")
	}
}

// loadMoleculeReleaseArtifacts returns, per role, the environment variables
// the CI artifact map sets: <PREFIX>_URL and <PREFIX>_CHECKSUM for an
// artifact, <PREFIX>_PACKAGES and <PREFIX>_PACKAGE_MANAGER for a Mist host.
func loadMoleculeReleaseArtifacts(path string) (map[string][]string, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Release     string                       `yaml:"release"`
		ManifestURL string                       `yaml:"manifest_url"`
		Arch        string                       `yaml:"arch"`
		Roles       map[string]map[string]string `yaml:"roles"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	if doc.Release == "" || !strings.Contains(doc.ManifestURL, "{release}") || doc.Arch == "" {
		return nil, fmt.Errorf("release, manifest_url with {release} and arch are required")
	}
	set := map[string][]string{}
	for role, entries := range doc.Roles {
		for prefix, source := range entries {
			kind, _, found := strings.Cut(source, ":")
			if !found {
				return nil, fmt.Errorf("role %s: %s source %q is not kind:name", role, prefix, source)
			}
			switch kind {
			case "native_binary", "mistserver", "infrastructure":
				set[role] = append(set[role], prefix+"_URL", prefix+"_CHECKSUM")
			case "mistserver_host":
				set[role] = append(set[role], prefix+"_PACKAGES", prefix+"_PACKAGE_MANAGER")
			default:
				return nil, fmt.Errorf("role %s: %s has unknown source kind %q", role, prefix, kind)
			}
		}
	}
	return set, nil
}
