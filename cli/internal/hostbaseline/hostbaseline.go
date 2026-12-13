// Package hostbaseline reads the host baseline (kernel sysctls, file limits,
// resolver policy and obsolete host files) from the node_tuning role's
// defaults, the only place its values are declared. Every CLI writer of a
// baseline value (`edge tune`, the macOS edge compose file) renders from here,
// so none keeps a copy that can fall behind the role.
package hostbaseline

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"frameworks/cli/internal/runtimeassets"

	"gopkg.in/yaml.v3"
)

// Paths inside the Ansible tree (runtimeassets.AnsibleFS) of the node_tuning
// files this package reads.
const (
	roleDir              = "collections/ansible_collections/frameworks/infra/roles/node_tuning"
	DefaultsPath         = roleDir + "/defaults/main.yml"
	coreSysctlTemplate   = roleDir + "/templates/sysctl_10-frameworks-baseline.conf.j2"
	edgeSysctlTemplate   = roleDir + "/templates/sysctl_20-frameworks-edge.conf.j2"
	limitsTemplate       = roleDir + "/templates/limits_10-frameworks-baseline.conf.j2"
	CoreSysctlFile       = "/etc/sysctl.d/90-frameworks-baseline.conf"
	EdgeSysctlFile       = "/etc/sysctl.d/91-frameworks-edge.conf"
	LimitsFile           = "/etc/security/limits.d/10-frameworks-baseline.conf"
	ResolverFile         = "/etc/systemd/resolved.conf.d/70-frameworks-unicast.conf"
	resolverFileContents = "[Resolve]\nLLMNR=no\nMulticastDNS=no\n"
)

// Limit is one pam_limits entry of node_tuning_limits.
type Limit struct {
	Domain string `yaml:"domain"`
	Type   string `yaml:"type"`
	Item   string `yaml:"item"`
	Value  string `yaml:"value"`
}

// Baseline is the host baseline node_tuning's defaults declare.
type Baseline struct {
	// Core is node_tuning_sysctl_core, written on every host.
	Core map[string]string
	// Edge is node_tuning_sysctl_edge, added on edge hosts.
	Edge map[string]string
	// Limits is node_tuning_limits.
	Limits []Limit
	// ObsoleteFiles is node_tuning_obsolete_files; a basename may be a glob.
	ObsoleteFiles []string
	// PreserveModified maps an obsolete file to the SHA-1 of every content a
	// release wrote there (node_tuning_obsolete_preserve_modified).
	PreserveModified map[string][]string

	templates map[string]string
}

type defaultsFile struct {
	Core             map[string]any      `yaml:"node_tuning_sysctl_core"`
	Edge             map[string]any      `yaml:"node_tuning_sysctl_edge"`
	Limits           []Limit             `yaml:"node_tuning_limits"`
	ObsoleteFiles    []string            `yaml:"node_tuning_obsolete_files"`
	PreserveModified map[string][]string `yaml:"node_tuning_obsolete_preserve_modified"`
}

// Load reads the baseline from the Ansible tree the CLI runs (the on-disk
// checkout for development builds, the embedded bundle for releases).
func Load() (Baseline, error) {
	fsys, err := runtimeassets.AnsibleFS()
	if err != nil {
		return Baseline{}, fmt.Errorf("host baseline: %w", err)
	}
	return LoadFS(fsys)
}

// LoadFS reads the baseline from an Ansible tree rooted at fsys.
func LoadFS(fsys fs.FS) (Baseline, error) {
	data, err := fs.ReadFile(fsys, DefaultsPath)
	if err != nil {
		return Baseline{}, fmt.Errorf("host baseline: read node_tuning defaults: %w", err)
	}
	b, err := Parse(data)
	if err != nil {
		return Baseline{}, err
	}
	b.templates = map[string]string{}
	for _, name := range []string{coreSysctlTemplate, edgeSysctlTemplate, limitsTemplate} {
		tmpl, err := fs.ReadFile(fsys, name)
		if err != nil {
			return Baseline{}, fmt.Errorf("host baseline: read %s: %w", name, err)
		}
		b.templates[name] = string(tmpl)
	}
	return b, nil
}

// Parse reads the baseline from the text of node_tuning's defaults/main.yml.
func Parse(data []byte) (Baseline, error) {
	var raw defaultsFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Baseline{}, fmt.Errorf("host baseline: parse node_tuning defaults: %w", err)
	}
	if len(raw.Core) == 0 || len(raw.Edge) == 0 || len(raw.Limits) == 0 {
		return Baseline{}, fmt.Errorf("host baseline: node_tuning defaults declare no sysctl or limits baseline")
	}
	return Baseline{
		Core:             stringValues(raw.Core),
		Edge:             stringValues(raw.Edge),
		Limits:           raw.Limits,
		ObsoleteFiles:    raw.ObsoleteFiles,
		PreserveModified: raw.PreserveModified,
	}, nil
}

func stringValues(in map[string]any) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = fmt.Sprint(v)
	}
	return out
}

// EdgeSysctls is the sysctl baseline of an edge host: the core keys plus the
// edge additions.
func (b Baseline) EdgeSysctls() map[string]string {
	out := maps.Clone(b.Core)
	maps.Copy(out, b.Edge)
	return out
}

// Value is the edge baseline value of key, or "" when the baseline does not
// set it.
func (b Baseline) Value(key string) string {
	if v, ok := b.Edge[key]; ok {
		return v
	}
	return b.Core[key]
}

// MustValue is Value for a key the caller requires; a key the defaults no
// longer declare panics, which the writers' tests catch.
func (b Baseline) MustValue(key string) string {
	v := b.Value(key)
	if v == "" {
		panic(fmt.Sprintf("host baseline: node_tuning defaults do not declare %s", key))
	}
	return v
}

// NoFile is the nofile limit the baseline gives every user ("*" domain,
// hard), or "" when it sets none.
func (b Baseline) NoFile() string {
	for _, l := range b.Limits {
		if l.Domain == "*" && l.Item == "nofile" && l.Type == "hard" {
			return l.Value
		}
	}
	return ""
}

// File is one host file the baseline writes, with its exact content.
type File struct {
	Path    string
	Content string
}

// EdgeFiles returns the files an edge host's baseline consists of, with the
// content node_tuning's templates render. keepLocalDiscovery leaves out the
// resolver drop-in that turns off LLMNR and mDNS.
func (b Baseline) EdgeFiles(keepLocalDiscovery bool) []File {
	files := []File{
		{Path: CoreSysctlFile, Content: renderLoop(b.templates[coreSysctlTemplate], sysctlLines(b.Core))},
		{Path: EdgeSysctlFile, Content: renderLoop(b.templates[edgeSysctlTemplate], sysctlLines(b.Edge))},
		{Path: LimitsFile, Content: renderLoop(b.templates[limitsTemplate], limitLines(b.Limits))},
	}
	if !keepLocalDiscovery {
		files = append(files, File{Path: ResolverFile, Content: resolverFileContents})
	}
	return files
}

func sysctlLines(values map[string]string) []string {
	keys := slices.Sorted(maps.Keys(values))
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+" = "+values[k])
	}
	return lines
}

func limitLines(limits []Limit) []string {
	lines := make([]string, 0, len(limits))
	for _, l := range limits {
		lines = append(lines, fmt.Sprintf("%-12s %-6s %-12s %s", l.Domain, l.Type, l.Item, l.Value))
	}
	return lines
}

// renderLoop renders a node_tuning file template, whose only logic is one
// loop writing a line per entry: the text before the loop verbatim, then the
// lines. Ansible's trim_blocks drops the newline after each block tag, so
// nothing else reaches the file.
func renderLoop(tmpl string, lines []string) string {
	head, _, found := strings.Cut(tmpl, "{% for")
	if !found || len(lines) == 0 {
		return head
	}
	return head + strings.Join(lines, "\n") + "\n"
}

// ObsoleteSysctlFiles are the obsolete files under a sysctl.d directory: the
// ones whose presence can still override a baseline value.
func (b Baseline) ObsoleteSysctlFiles() []string {
	var out []string
	for _, f := range b.ObsoleteFiles {
		if strings.HasPrefix(f, "/etc/sysctl.d/") {
			out = append(out, f)
		}
	}
	return out
}
