// Validator + JSON generator for docs/platform-features.yaml.
//
// Validates that every GraphQL operation, MCP tool, webapp route, and docs page
// referenced by the registry actually exists in the repo, and that every
// example document parses and validates against schema.graphql. Emits a flattened
// JSON copy at website_application/src/lib/features/registry.json for the
// webapp's /developer/features browser to consume, the docs capability pages,
// the serverInfo feature list, and website_marketing/src/data/status.json
// (see status.go) for the marketing site's status surfaces.
//
// Write the artifacts via `make generate-feature-registry`; verify them (non-mutating, CI-safe) via
// `make verify-feature-registry` (runs this with -check).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"gopkg.in/yaml.v3"
)

type SurfaceReq struct {
	Required              bool   `yaml:"required" json:"required"`
	Reason                string `yaml:"reason,omitempty" json:"reason,omitempty"`
	Sensitive             bool   `yaml:"sensitive,omitempty" json:"sensitive,omitempty"`
	ReturnsSecretMaterial bool   `yaml:"returns_secret_material,omitempty" json:"returns_secret_material,omitempty"`
	RequiresConfirmation  bool   `yaml:"requires_confirmation,omitempty" json:"requires_confirmation,omitempty"`
	AuditEvents           bool   `yaml:"audit_events,omitempty" json:"audit_events,omitempty"`
	PaymentAuthority      bool   `yaml:"payment_authority,omitempty" json:"payment_authority,omitempty"`
	CostAffecting         bool   `yaml:"cost_affecting,omitempty" json:"cost_affecting,omitempty"`
	DestructiveAdjacent   bool   `yaml:"destructive_adjacent,omitempty" json:"destructive_adjacent,omitempty"`
}

type GraphQLSurface struct {
	Mutations     []string `yaml:"mutations,omitempty" json:"mutations,omitempty"`
	Queries       []string `yaml:"queries,omitempty" json:"queries,omitempty"`
	Subscriptions []string `yaml:"subscriptions,omitempty" json:"subscriptions,omitempty"`
	Fields        []string `yaml:"fields,omitempty" json:"fields,omitempty"`
}

type MCPSurface struct {
	Tools []string `yaml:"tools,omitempty" json:"tools,omitempty"`
}

// CLISurface lists `frameworks` command paths (e.g. "edge update"); every
// space-separated segment is validated against cobra Use: declarations in
// cli/cmd/*.go.
type CLISurface struct {
	Commands []string `yaml:"commands,omitempty" json:"commands,omitempty"`
}

type WebappSurface struct {
	Routes []string `yaml:"routes,omitempty" json:"routes,omitempty"`
}

type DocsSurface struct {
	Pages []string `yaml:"pages,omitempty" json:"pages,omitempty"`
}

type Surfaces struct {
	GraphQL GraphQLSurface `yaml:"graphql,omitempty" json:"graphql"`
	MCP     MCPSurface     `yaml:"mcp,omitempty" json:"mcp"`
	CLI     CLISurface     `yaml:"cli,omitempty" json:"cli"`
	Webapp  WebappSurface  `yaml:"webapp,omitempty" json:"webapp"`
	Docs    DocsSurface    `yaml:"docs,omitempty" json:"docs"`
}

type Example struct {
	Title string `yaml:"title" json:"title"`
	Query string `yaml:"query" json:"query"`
}

type Configurability struct {
	CostAffecting         bool   `yaml:"cost_affecting,omitempty" json:"cost_affecting,omitempty"`
	SecurityAffecting     bool   `yaml:"security_affecting,omitempty" json:"security_affecting,omitempty"`
	TenantDefault         string `yaml:"tenant_default,omitempty" json:"tenant_default,omitempty"`
	PerResourceOverride   string `yaml:"per_resource_override,omitempty" json:"per_resource_override,omitempty"`
	EffectiveValueVisible string `yaml:"effective_value_visible,omitempty" json:"effective_value_visible,omitempty"`
	EntitlementBounds     string `yaml:"entitlement_bounds,omitempty" json:"entitlement_bounds,omitempty"`
	AuditEvents           string `yaml:"audit_events,omitempty" json:"audit_events,omitempty"`
	Undo                  string `yaml:"undo,omitempty" json:"undo,omitempty"`
	DryRun                string `yaml:"dry_run,omitempty" json:"dry_run,omitempty"`
}

type Feature struct {
	Slug             string                `yaml:"slug" json:"slug"`
	Name             string                `yaml:"name" json:"name"`
	Area             string                `yaml:"area" json:"area"`
	Kind             string                `yaml:"kind,omitempty" json:"kind"`
	Audience         string                `yaml:"audience,omitempty" json:"audience"`
	Description      string                `yaml:"description,omitempty" json:"description,omitempty"`
	Status           string                `yaml:"status" json:"status"`
	GapReason        string                `yaml:"gap_reason,omitempty" json:"gap_reason,omitempty"`
	Horizon          string                `yaml:"horizon,omitempty" json:"horizon,omitempty"`
	Maturity         string                `yaml:"maturity,omitempty" json:"maturity,omitempty"`
	Note             string                `yaml:"note,omitempty" json:"note,omitempty"`
	Roadmap          string                `yaml:"roadmap,omitempty" json:"roadmap,omitempty"`
	Showcase         *Showcase             `yaml:"showcase,omitempty" json:"-"`
	RequiredSurfaces map[string]SurfaceReq `yaml:"required_surfaces" json:"required_surfaces"`
	Configurability  *Configurability      `yaml:"configurability,omitempty" json:"configurability,omitempty"`
	Surfaces         Surfaces              `yaml:"surfaces,omitempty" json:"surfaces"`
	Examples         []Example             `yaml:"examples,omitempty" json:"examples,omitempty"`
	DependsOn        []string              `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	Related          []string              `yaml:"related,omitempty" json:"related,omitempty"`
	Aliases          []string              `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	EnforcedBy       []string              `yaml:"enforced_by,omitempty" json:"enforced_by,omitempty"`
	Subitems         []Feature             `yaml:"subitems,omitempty" json:"subitems,omitempty"`

	// Computed (not in YAML)
	ActualSurfaces map[string]bool `yaml:"-" json:"actual_surfaces"`
	// Enables is the derived reverse of DependsOn across the whole registry.
	Enables []string `yaml:"-" json:"enables,omitempty"`
	// FamilySurfaces is own ∪ subitem ActualSurfaces; set on parents only.
	FamilySurfaces map[string]bool `yaml:"-" json:"family_surfaces,omitempty"`
}

// pillarOrder is the canonical product ordering for top-level `area` values;
// it drives section order in the generated MDX matrix and is the allowed set
// for validation. Subitems inherit their parent's pillar and must not set area.
var pillarOrder = []string{
	"streaming",
	"playback",
	"media-library",
	"processing",
	"analytics",
	"infrastructure",
	"commerce",
	"developer",
	"engagement",
	"account",
}

var pillarLabels = map[string]string{
	"streaming":      "Streaming",
	"playback":       "Playback",
	"media-library":  "Media Library",
	"processing":     "Processing & AI",
	"analytics":      "Analytics & Observability",
	"infrastructure": "Infrastructure & BYOC",
	"commerce":       "Commerce & Billing",
	"developer":      "Developer Platform & Agents",
	"engagement":     "Engagement & Interactivity",
	"account":        "Account & Apps",
}

type Registry struct {
	Features []Feature `yaml:"features" json:"features"`
}

// enforcementGate is a server-side gate a feature can name in enforced_by.
// CapabilitiesField is the Type.field in schema.graphql that describes the
// gate to clients; Enforcers are the repo-relative files that enforce it.
type enforcementGate struct {
	CapabilitiesField string
	Enforcers         []string
}

// enforcementGates is the closed set of gates enforced_by may reference. Every
// gate must keep a capabilities field in the schema and enforcer files on disk.
var enforcementGates = map[string]enforcementGate{
	"platform-operator": {
		CapabilitiesField: "TenantCapabilities.platformOperator",
		Enforcers:         []string{"api_gateway/internal/resolvers/platform_admin.go"},
	},
	"recording-retention": {
		CapabilitiesField: "TenantCapabilities.recordingRetention",
		Enforcers:         []string{"api_control/internal/grpc/media_retention.go"},
	},
	"processing-customizable": {
		CapabilitiesField: "TenantCapabilities.processingCustomizable",
		Enforcers:         []string{"api_control/internal/grpc/server.go"},
	},
	"custom-subdomain": {
		CapabilitiesField: "TenantCapabilities.customSubdomain",
		Enforcers:         []string{"api_tenants/internal/grpc/tenant_capabilities.go"},
	},
	"custom-domain": {
		CapabilitiesField: "TenantCapabilities.customDomain",
		Enforcers:         []string{"api_tenants/internal/grpc/tenant_capabilities.go"},
	},
	"cluster-media-ingest": {
		CapabilitiesField: "ClusterMediaCapabilities.ingest",
		Enforcers:         []string{"pkg/placement/consent.go", "api_balancing/internal/balancer/placement_authority.go"},
	},
	"cluster-media-playback": {
		CapabilitiesField: "ClusterMediaCapabilities.playback",
		Enforcers:         []string{"pkg/placement/consent.go", "api_balancing/internal/balancer/placement_authority.go"},
	},
	"cluster-media-storage": {
		CapabilitiesField: "ClusterMediaCapabilities.storage",
		Enforcers:         []string{"api_balancing/internal/control/resolver.go"},
	},
	"cluster-media-processing": {
		CapabilitiesField: "ClusterMediaCapabilities.processing",
		Enforcers:         []string{"api_balancing/internal/handlers/livepeer_auth.go"},
	},
}

type validator struct {
	repoRoot            string
	schema              *ast.Schema
	schemaMutations     map[string]bool
	schemaQueries       map[string]bool
	schemaSubscriptions map[string]bool
	schemaFields        map[string]bool
	mcpTools            map[string]string // tool name → file path
	cliCommands         map[string]bool   // cobra Use: tokens from cli/cmd
	errors              []string
}

func main() {
	var emitJSON bool
	var checkOnly bool
	flag.BoolVar(&emitJSON, "emit-json", true, "emit website_application/src/lib/features/registry.json")
	flag.BoolVar(&checkOnly, "check", false, "verify generated artifacts match on-disk files without writing (drift → exit 1); independent of git so it is correct on a dirty tree")
	flag.Parse()

	repoRoot, err := findRepoRoot()
	if err != nil {
		die("locate repo root: %v", err)
	}

	yamlPath := filepath.Join(repoRoot, "docs", "platform-features.yaml")
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		die("read %s: %v", yamlPath, err)
	}

	var reg Registry
	if err := yaml.Unmarshal(data, &reg); err != nil {
		die("parse %s: %v", yamlPath, err)
	}

	v := &validator{repoRoot: repoRoot}
	if err := v.loadSchema(); err != nil {
		die("load schema: %v", err)
	}
	if err := v.loadMCPTools(); err != nil {
		die("load MCP tools: %v", err)
	}
	if err := v.loadCLICommands(); err != nil {
		die("load CLI commands: %v", err)
	}

	v.validateHierarchy(&reg)
	for i := range reg.Features {
		f := &reg.Features[i]
		v.validateFeature(f)
		f.computeActualSurfaces()
		for j := range f.Subitems {
			v.validateFeature(&f.Subitems[j])
			f.Subitems[j].computeActualSurfaces()
		}
		f.computeFamilySurfaces()
	}
	v.validateRelations(&reg)
	v.validateEnforcement(&reg)
	sections, roadmapErr := loadRoadmapSections(repoRoot)
	if roadmapErr != nil {
		die("load roadmap sections: %v", roadmapErr)
	}
	v.validateStatusFields(&reg, sections, loadMarketingRoutes(repoRoot), loadMarketingFigures(repoRoot))
	// The marketing sources are not generator inputs, so their literals gate
	// verification only and never block regenerating the artifacts.
	if checkOnly {
		v.checkMarketingStatusConsumers(repoRoot)
	}

	// Cross-cutting check: any reachable GraphQL field must be wired to a
	// real resolver. gqlgen can regenerate panic stubs when resolver method
	// signatures drift; this catches that before a request can hit the field.
	v.checkResolverStubs(&reg)

	if len(v.errors) > 0 {
		fmt.Fprintln(os.Stderr, "✗ Feature registry validation failed:")
		for _, e := range v.errors {
			fmt.Fprintln(os.Stderr, "  - "+e)
		}
		os.Exit(1)
	}
	total := 0
	for _, f := range reg.Features {
		total += 1 + len(f.Subitems)
	}
	fmt.Printf("✓ Feature registry validated (%d families, %d features)\n", len(reg.Features), total)

	if emitJSON {
		productReg := filterAudience(reg, "product")

		buf, err := json.MarshalIndent(productReg, "", "  ")
		if err != nil {
			die("marshal json: %v", err)
		}
		featuresGo, err := renderPlatformFeaturesGo(shippedProductSlugs(productReg))
		if err != nil {
			die("format platform features: %v", err)
		}
		statusJSON, err := renderStatusJSON(productReg)
		if err != nil {
			die("marshal status json: %v", err)
		}

		// Every generated artifact and its expected bytes. --check compares these against disk directly
		// (never git), so it is correct even when the working tree already carries the intended new state.
		outputs := []struct {
			path    string
			content []byte
		}{
			{filepath.Join(repoRoot, "website_application", "src", "lib", "features", "registry.json"), append(buf, '\n')},
			{filepath.Join(repoRoot, "website_docs", "src", "content", "docs", "platform", "feature-matrix.mdx"), []byte(renderMatrixMDX(productReg))},
			{filepath.Join(repoRoot, "website_docs", "src", "content", "docs", "platform", "platform-capabilities.mdx"), []byte(renderCapabilitiesMDX(reg))},
			{filepath.Join(repoRoot, "pkg", "platformfeatures", "registry_gen.go"), featuresGo},
			{filepath.Join(repoRoot, filepath.FromSlash(marketingStatusPath)), statusJSON},
		}

		if checkOnly {
			var drift []string
			for _, o := range outputs {
				existing, err := os.ReadFile(o.path)
				if err != nil || !bytes.Equal(existing, o.content) {
					drift = append(drift, relativeOrAbs(repoRoot, o.path))
				}
			}
			if len(drift) > 0 {
				fmt.Fprintln(os.Stderr, "✗ Generated feature artifacts are out of date:")
				for _, p := range drift {
					fmt.Fprintln(os.Stderr, "  - "+p)
				}
				fmt.Fprintln(os.Stderr, "  Run 'make generate-feature-registry' locally and commit the result.")
				os.Exit(1)
			}
			fmt.Println("✓ Generated feature artifacts are up to date")
			return
		}

		for _, o := range outputs {
			if err := os.MkdirAll(filepath.Dir(o.path), 0o755); err != nil {
				die("mkdir %s: %v", filepath.Dir(o.path), err)
			}
			if err := os.WriteFile(o.path, o.content, 0o644); err != nil {
				die("write %s: %v", o.path, err)
			}
			fmt.Printf("✓ Wrote %s\n", relativeOrAbs(repoRoot, o.path))
		}
	}
}

// filterAudience returns a shallow-copied registry containing only rows whose
// audience matches. A non-matching parent drops its whole family; a matching
// parent keeps only its matching subitems.
func filterAudience(reg Registry, audience string) Registry {
	out := Registry{Features: make([]Feature, 0, len(reg.Features))}
	for _, f := range reg.Features {
		if f.Audience != audience {
			continue
		}
		if len(f.Subitems) > 0 {
			kept := make([]Feature, 0, len(f.Subitems))
			for _, s := range f.Subitems {
				if s.Audience == audience {
					kept = append(kept, s)
				}
			}
			f.Subitems = kept
		}
		out.Features = append(out.Features, f)
	}
	return out
}

// relativeOrAbs returns the path relative to base, falling back to the
// absolute path when filepath.Rel would error (different volumes etc.).
func relativeOrAbs(base, target string) string {
	if rel, err := filepath.Rel(base, target); err == nil {
		return rel
	}
	return target
}

// renderMatrixMDX emits a Starlight-compatible MDX feature matrix grouped by
// pillar, in curated pillarOrder / YAML order. Roadmap rows are included as
// "Planned" (surfaces shown as "—" since their references are unvalidated);
// ActualSurfaces/FamilySurfaces are expected to be computed already.
func renderMatrixMDX(reg Registry) string {
	areas := map[string][]Feature{}
	for _, f := range reg.Features {
		areas[f.Area] = append(areas[f.Area], f)
	}
	keys := make([]string, 0, len(pillarOrder))
	for _, p := range pillarOrder {
		if len(areas[p]) > 0 {
			keys = append(keys, p)
		}
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("title: Platform capabilities\n")
	b.WriteString("description: What FrameWorks exposes across APIs, agents, dashboard workflows, and docs.\n")
	b.WriteString("---\n\n")
	b.WriteString("FrameWorks capabilities are available through the GraphQL API, MCP tools, dashboard, CLI, and documented operator workflows. This matrix shows what is usable now, what is expanding, and what remains planned. For a shorter tour of the product, see the [showcase](%MARKETING_URL%/showcase).\n\n")
	b.WriteString("## Why teams pick FrameWorks\n\n")
	b.WriteString("- **Sovereign deployment options** — use FrameWorks hosted, attach your own edge nodes to it, or self-host the entire stack with the CLI and GitOps.\n")
	b.WriteString("- **Complete live-video workflow** — ingest, playback, multistreaming, playback access control, 24/7 DVR, chapters, clips, VOD, thumbnails, and analytics in one control plane.\n")
	b.WriteString("- **Deep routing and QoE visibility** — see viewer routing, stream health, geography, quality, and node performance instead of treating delivery as a black box.\n")
	b.WriteString("- **Agent-native operations** — the dashboard, GraphQL API, and MCP tools expose the same platform controls for humans, automation, and AI agents.\n\n")
	b.WriteString("## Availability key\n\n")
	b.WriteString("- **Available** — ready to use today; availability can still depend on account tier, deployment, and configuration.\n")
	b.WriteString("- **Expanding** — the core capability is live; a specific surface or workflow is actively shipping. The row says what is not there yet.\n")
	b.WriteString("- **(beta)** — usable today, with interfaces that will still change in breaking ways.\n")
	b.WriteString("- **Planned** — not yet usable; included so the matrix shows the full capability scope. Sequencing and detail live on the [Roadmap](/roadmap).\n")
	b.WriteString("- **Not available** — outside the supported product; listed so the scope boundary is explicit.\n\n")
	b.WriteString("Rows marked *(foundation)* are platform building blocks whose value shows up through the product capabilities built on them.\n\n")
	b.WriteString("## Capability matrix\n\n")

	surfaceLabel := map[string]string{"graphql": "API", "mcp": "Agents (MCP)", "cli": "CLI", "webapp": "Dashboard", "docs": "Docs"}
	surfaceKeys := []string{"graphql", "mcp", "cli", "webapp", "docs"}
	surfaceSummary := func(f Feature) string {
		if f.Status == "roadmap" {
			return "—"
		}
		actual := f.ActualSurfaces
		if f.FamilySurfaces != nil {
			actual = f.FamilySurfaces
		}
		available := []string{}
		for _, s := range surfaceKeys {
			if actual[s] {
				available = append(available, surfaceLabel[s])
			}
		}
		if len(available) == 0 {
			return "—"
		}
		return strings.Join(available, ", ")
	}

	for _, area := range keys {
		fmt.Fprintf(&b, "### %s\n\n", publicAreaLabel(area))
		if pillarHasRoadmapRows(areas[area]) {
			fmt.Fprintf(&b, "Planned items in this area are detailed on the [Roadmap](/roadmap#%s).\n\n", anchorSlug(publicAreaLabel(area)))
		}
		b.WriteString("| Capability | Availability | Surfaces | What it does |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		row := func(f Feature, child bool) {
			description := strings.TrimSpace(f.Description)
			if description == "" {
				description = f.Name
			}
			name := fmt.Sprintf("**%s**", f.Name)
			if child {
				name = "↳ " + f.Name
			}
			if f.Kind == "foundation" {
				name += " *(foundation)*"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", name, availabilityCell(f), escapeMDXCell(surfaceSummary(f)), describeCell(f, description))
		}
		for _, f := range areas[area] {
			row(f, false)
			for _, s := range f.Subitems {
				row(s, true)
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("The [Roadmap](/roadmap) carries sequencing and detail for planned work; this matrix shows the full capability scope, shipped and planned alike.\n")
	return b.String()
}

// renderCapabilitiesMDX emits the full-inventory capability page: every
// registry row regardless of audience, with platform-audience rows marked.
// The public feature matrix stays the product-only view; this page is the
// single place the complete platform capability set (including internals
// like HA, PKI, mesh, and orchestration machinery) is enumerable.
func renderCapabilitiesMDX(reg Registry) string {
	areas := map[string][]Feature{}
	for _, f := range reg.Features {
		areas[f.Area] = append(areas[f.Area], f)
	}
	keys := make([]string, 0, len(pillarOrder))
	for _, p := range pillarOrder {
		if len(areas[p]) > 0 {
			keys = append(keys, p)
		}
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("title: Platform capability inventory\n")
	b.WriteString("description: FrameWorks product features and the platform capabilities that support them.\n")
	b.WriteString("---\n\n")
	b.WriteString("This broader inventory includes the [product capability matrix](/platform/feature-matrix) and the infrastructure, trust, and orchestration capabilities behind it. Rows marked *(platform)* are operated capabilities, not customer-facing features. For a shorter tour of the product, see the [showcase](%MARKETING_URL%/showcase).\n\n")

	surfaceLabel := map[string]string{"graphql": "API", "mcp": "Agents (MCP)", "cli": "CLI", "webapp": "Dashboard", "docs": "Docs"}
	surfaceKeys := []string{"graphql", "mcp", "cli", "webapp", "docs"}
	surfaceSummary := func(f Feature) string {
		if f.Status == "roadmap" {
			return "—"
		}
		actual := f.ActualSurfaces
		if f.FamilySurfaces != nil {
			actual = f.FamilySurfaces
		}
		available := []string{}
		for _, s := range surfaceKeys {
			if actual[s] {
				available = append(available, surfaceLabel[s])
			}
		}
		if len(available) == 0 {
			return "—"
		}
		return strings.Join(available, ", ")
	}

	for _, area := range keys {
		fmt.Fprintf(&b, "### %s\n\n", publicAreaLabel(area))
		b.WriteString("| Capability | Availability | Surfaces | Description |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		row := func(f Feature, child bool) {
			description := strings.TrimSpace(f.Description)
			if description == "" {
				description = f.Name
			}
			name := fmt.Sprintf("**%s**", f.Name)
			if child {
				name = "↳ " + f.Name
			}
			if f.Kind == "foundation" {
				name += " *(foundation)*"
			}
			if f.Audience == "platform" {
				name += " *(platform)*"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", name, availabilityCell(f), escapeMDXCell(surfaceSummary(f)), describeCell(f, description))
		}
		for _, f := range areas[area] {
			row(f, false)
			for _, s := range f.Subitems {
				row(s, true)
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("Product-facing sequencing lives on the [Roadmap](/roadmap); this inventory is regenerated from `docs/platform-features.yaml` by `make generate-feature-registry`.\n")
	return b.String()
}

func pillarHasRoadmapRows(fs []Feature) bool {
	for _, f := range fs {
		if f.Status == "roadmap" {
			return true
		}
		for _, s := range f.Subitems {
			if s.Status == "roadmap" {
				return true
			}
		}
	}
	return false
}

// anchorSlug mirrors github-slugger (used by Starlight for heading ids):
// lowercase, drop everything but [a-z0-9 -], then each space becomes a
// hyphen — "Processing & AI" → "processing--ai".
func anchorSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// availabilityCell is the matrix availability label, marked for beta rows and
// linked to the row's roadmap section when it has one.
func availabilityCell(f Feature) string {
	label := publicStatusLabel(f.Status)
	if f.Maturity == "beta" {
		label += " (beta)"
	}
	if f.Roadmap != "" {
		return fmt.Sprintf("[%s](/roadmap#%s)", label, f.Roadmap)
	}
	return label
}

// describeCell is the escaped description followed by the row's public note.
func describeCell(f Feature, description string) string {
	cell := escapeMDXCell(compactWhitespace(description))
	if note := strings.TrimSpace(f.Note); note != "" {
		cell += " *" + escapeMDXCell(compactWhitespace(note)) + "*"
	}
	return cell
}

func publicStatusLabel(status string) string {
	switch status {
	case "shipped":
		return "Available"
	case "partial":
		return "Expanding"
	case "gap":
		return "Not available"
	case "roadmap":
		return "Planned"
	default:
		return status
	}
}

func publicAreaLabel(area string) string {
	if label, ok := pillarLabels[area]; ok {
		return label
	}
	if area == "" {
		return "Other"
	}
	return strings.ToUpper(area[:1]) + area[1:]
}

func compactWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// escapeMDXCell escapes characters that would break a Markdown table cell
// rendered through MDX: pipes terminate cells; `<` opens a JSX tag; `{` opens
// a JSX expression (e.g. npm package shorthand "player-{core,react}").
func escapeMDXCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "{", "&#123;")
	s = strings.ReplaceAll(s, "}", "&#125;")
	return s
}

func (f *Feature) computeActualSurfaces() {
	f.ActualSurfaces = map[string]bool{
		"graphql": len(f.Surfaces.GraphQL.Mutations) > 0 || len(f.Surfaces.GraphQL.Queries) > 0 || len(f.Surfaces.GraphQL.Subscriptions) > 0 || len(f.Surfaces.GraphQL.Fields) > 0,
		"mcp":     len(f.Surfaces.MCP.Tools) > 0,
		"cli":     len(f.Surfaces.CLI.Commands) > 0,
		"webapp":  len(f.Surfaces.Webapp.Routes) > 0,
		"docs":    len(f.Surfaces.Docs.Pages) > 0,
	}
}

// computeFamilySurfaces sets FamilySurfaces (own ∪ subitem surfaces) on
// parents so renderers can show what a family covers without treating a
// grouping row's empty surface list as "nothing shipped". Requires
// computeActualSurfaces to have run on the row and all subitems.
func (f *Feature) computeFamilySurfaces() {
	if len(f.Subitems) == 0 {
		return
	}
	union := map[string]bool{}
	maps.Copy(union, f.ActualSurfaces)
	for i := range f.Subitems {
		for k, ok := range f.Subitems[i].ActualSurfaces {
			if ok {
				union[k] = true
			}
		}
	}
	f.FamilySurfaces = union
}

// validateHierarchy enforces the two-level shape of the registry: top-level
// rows carry a pillar `area` from pillarOrder, subitems inherit it (and must
// not set their own), nesting is one level deep, and slugs are globally
// unique so /developer/features/[slug] URLs stay unambiguous.
func (v *validator) validateHierarchy(reg *Registry) {
	pillars := map[string]bool{}
	for _, p := range pillarOrder {
		pillars[p] = true
	}
	seen := map[string]bool{}
	claim := func(slug string) {
		if slug == "" {
			v.errf("feature with empty slug")
			return
		}
		if seen[slug] {
			v.errf("%s: duplicate slug", slug)
		}
		seen[slug] = true
	}
	for i := range reg.Features {
		f := &reg.Features[i]
		claim(f.Slug)
		if !pillars[f.Area] {
			v.errf("%s: area %q is not a known pillar (%s)", f.Slug, f.Area, strings.Join(pillarOrder, ", "))
		}
		for j := range f.Subitems {
			s := &f.Subitems[j]
			claim(s.Slug)
			if s.Area != "" {
				v.errf("%s: subitems inherit the parent pillar; remove area %q", s.Slug, s.Area)
			}
			if len(s.Subitems) > 0 {
				v.errf("%s: subitems cannot have their own subitems (one level of nesting only)", s.Slug)
			}
		}
	}
}

// validateRelations checks kind, depends_on, related, and aliases across the
// whole registry, then derives the reverse dependency edges (Enables).
// Runs after validateHierarchy (slug uniqueness) and computeActualSurfaces.
func (v *validator) validateRelations(reg *Registry) {
	bySlug := map[string]*Feature{}
	walk := func(fn func(f *Feature)) {
		for i := range reg.Features {
			fn(&reg.Features[i])
			for j := range reg.Features[i].Subitems {
				fn(&reg.Features[i].Subitems[j])
			}
		}
	}
	walk(func(f *Feature) { bySlug[f.Slug] = f })

	names := map[string]bool{}
	for slug := range bySlug {
		names[slug] = true
	}
	// Audience defaults to product; subitems inherit their parent's audience
	// unless they set their own. Product surfaces (registry.json, the public
	// feature matrix) only render audience=product; the generated
	// platform-capabilities page renders the full inventory.
	for i := range reg.Features {
		f := &reg.Features[i]
		if f.Audience == "" {
			f.Audience = "product"
		}
		for j := range f.Subitems {
			if f.Subitems[j].Audience == "" {
				f.Subitems[j].Audience = f.Audience
			}
		}
	}
	walk(func(f *Feature) {
		switch f.Audience {
		case "product", "platform":
		default:
			v.errf("%s: invalid audience %q (must be product|platform)", f.Slug, f.Audience)
		}
		switch f.Kind {
		case "":
			f.Kind = "product"
		case "product", "foundation":
		default:
			v.errf("%s: invalid kind %q (must be product|foundation)", f.Slug, f.Kind)
		}
		for _, dep := range f.DependsOn {
			if dep == f.Slug {
				v.errf("%s: depends_on references itself", f.Slug)
			} else if bySlug[dep] == nil {
				v.errf("%s: depends_on target %q is not a known slug", f.Slug, dep)
			}
		}
		for _, rel := range f.Related {
			if bySlug[rel] == nil {
				v.errf("%s: related target %q is not a known slug", f.Slug, rel)
			}
		}
		for _, alias := range f.Aliases {
			if names[alias] {
				v.errf("%s: alias %q collides with an existing slug or alias", f.Slug, alias)
			}
			names[alias] = true
		}
	})

	// Cycle check over depends_on: 0 = unvisited, 1 = in stack, 2 = done.
	state := map[string]int{}
	var visit func(slug string) bool
	visit = func(slug string) bool {
		switch state[slug] {
		case 1:
			return false
		case 2:
			return true
		}
		state[slug] = 1
		if f := bySlug[slug]; f != nil {
			for _, dep := range f.DependsOn {
				if bySlug[dep] != nil && !visit(dep) {
					v.errf("%s: depends_on cycle via %q", slug, dep)
					state[slug] = 2
					return true // report once per entry point
				}
			}
		}
		state[slug] = 2
		return true
	}
	for slug := range bySlug {
		visit(slug)
	}

	walk(func(f *Feature) {
		for _, dep := range f.DependsOn {
			if target := bySlug[dep]; target != nil {
				target.Enables = append(target.Enables, f.Slug)
			}
		}
	})
	walk(func(f *Feature) { sort.Strings(f.Enables) })
}

func (v *validator) validateFeature(f *Feature) {
	if f.Status == "roadmap" && strings.TrimSpace(f.GapReason) == "" {
		v.errf("%s: status=roadmap requires gap_reason", f.Slug)
	}
	v.validateConfigurability(f)
	v.validateExamples(f)

	if f.Status == "roadmap" {
		// Roadmap rows skip reference validation; they describe future intent.
		return
	}

	for _, m := range f.Surfaces.GraphQL.Mutations {
		if !v.schemaMutations[m] {
			v.errf("%s: GraphQL mutation %q not found in schema.graphql", f.Slug, m)
		}
	}
	for _, q := range f.Surfaces.GraphQL.Queries {
		if !v.schemaQueries[q] {
			v.errf("%s: GraphQL query %q not found in schema.graphql", f.Slug, q)
		}
	}
	for _, s := range f.Surfaces.GraphQL.Subscriptions {
		if !v.schemaSubscriptions[s] {
			v.errf("%s: GraphQL subscription %q not found in schema.graphql", f.Slug, s)
		}
	}
	for _, field := range f.Surfaces.GraphQL.Fields {
		if !v.schemaFields[field] {
			v.errf("%s: GraphQL field %q not found in schema.graphql (use Type.field)", f.Slug, field)
		}
	}
	for _, t := range f.Surfaces.MCP.Tools {
		if _, ok := v.mcpTools[t]; !ok {
			v.errf("%s: MCP tool %q not registered under api_gateway/internal/mcp/tools/", f.Slug, t)
		}
	}
	for _, c := range f.Surfaces.CLI.Commands {
		for seg := range strings.FieldsSeq(c) {
			if !v.cliCommands[seg] {
				v.errf("%s: CLI command %q — segment %q has no cobra Use: declaration under cli/cmd/", f.Slug, c, seg)
			}
		}
	}
	for _, r := range f.Surfaces.Webapp.Routes {
		if !v.routeExists(r) {
			v.errf("%s: webapp route %q has no +page.svelte under website_application/src/routes/", f.Slug, r)
		}
	}
	for _, p := range f.Surfaces.Docs.Pages {
		if !v.docsPageExists(p) {
			v.errf("%s: docs page %q not found under website_docs/src/content/docs/", f.Slug, p)
		}
	}

	// Status sanity: if required surface is unmet, status must be partial or gap.
	missing := []string{}
	for surface, req := range f.RequiredSurfaces {
		if !req.Required {
			continue
		}
		f.computeActualSurfaces()
		if !f.ActualSurfaces[surface] {
			missing = append(missing, surface)
		}
	}
	switch f.Status {
	case "shipped":
		if len(missing) > 0 {
			sort.Strings(missing)
			v.errf("%s: status=shipped but required surfaces missing: %s", f.Slug, strings.Join(missing, ", "))
		}
	case "partial":
		// All required surfaces being filled at the row level (any-op-present)
		// doesn't mean a feature is complete — it might still be missing specific
		// operations (e.g. signing-keys MCP exists for read but not for create).
		// Require gap_reason so the partial status is justified in writing.
		if f.GapReason == "" {
			v.errf("%s: status=partial requires gap_reason", f.Slug)
		}
	case "gap":
		if len(missing) == 0 {
			v.errf("%s: status=gap but all required surfaces are filled — should be shipped or partial", f.Slug)
		}
		if f.GapReason == "" {
			v.errf("%s: status=gap requires gap_reason", f.Slug)
		}
	case "roadmap":
		// handled above
	default:
		v.errf("%s: invalid status %q (must be shipped|partial|gap|roadmap)", f.Slug, f.Status)
	}
}

// validateEnforcement checks every gate in the closed set against the schema
// and the enforcer files, then rejects enforced_by entries outside the set.
func (v *validator) validateEnforcement(reg *Registry) {
	gates := make([]string, 0, len(enforcementGates))
	for gate := range enforcementGates {
		gates = append(gates, gate)
	}
	sort.Strings(gates)
	for _, gate := range gates {
		def := enforcementGates[gate]
		if !v.schemaFields[def.CapabilitiesField] {
			v.errf("enforcement gate %q: capabilities field %q not found in schema.graphql", gate, def.CapabilitiesField)
		}
		if len(def.Enforcers) == 0 {
			v.errf("enforcement gate %q names no enforcer file", gate)
		}
		for _, enforcer := range def.Enforcers {
			if !fileExists(filepath.Join(v.repoRoot, filepath.FromSlash(enforcer))) {
				v.errf("enforcement gate %q: enforcer file %q does not exist", gate, enforcer)
			}
		}
	}
	check := func(f *Feature) {
		seen := map[string]bool{}
		for _, gate := range f.EnforcedBy {
			if _, ok := enforcementGates[gate]; !ok {
				v.errf("%s: enforced_by gate %q is not a known gate (%s)", f.Slug, gate, strings.Join(gates, ", "))
			}
			if seen[gate] {
				v.errf("%s: enforced_by lists %q twice", f.Slug, gate)
			}
			seen[gate] = true
		}
	}
	for i := range reg.Features {
		check(&reg.Features[i])
		for j := range reg.Features[i].Subitems {
			check(&reg.Features[i].Subitems[j])
		}
	}
}

// shippedProductSlugs returns the sorted slugs of shipped rows, parents and
// subitems alike, in an audience-filtered registry.
func shippedProductSlugs(reg Registry) []string {
	var slugs []string
	for _, f := range reg.Features {
		if f.Status == "shipped" {
			slugs = append(slugs, f.Slug)
		}
		for _, s := range f.Subitems {
			if s.Status == "shipped" {
				slugs = append(slugs, s.Slug)
			}
		}
	}
	sort.Strings(slugs)
	return slugs
}

// renderPlatformFeaturesGo emits pkg/platformfeatures/registry_gen.go, the
// shipped product feature list serverInfo reports.
func renderPlatformFeaturesGo(slugs []string) ([]byte, error) {
	var b strings.Builder
	b.WriteString("// Code generated by scripts/registry from docs/platform-features.yaml. DO NOT EDIT.\n\n")
	b.WriteString("// Package platformfeatures lists the product features this build ships.\n")
	b.WriteString("package platformfeatures\n\n")
	b.WriteString("// shipped holds the sorted slugs of shipped product-audience features,\n")
	b.WriteString("// subitems included.\n")
	b.WriteString("var shipped = []string{\n")
	for _, slug := range slugs {
		fmt.Fprintf(&b, "\t%q,\n", slug)
	}
	b.WriteString("}\n\n")
	b.WriteString("// Shipped returns a copy of the sorted shipped product feature slugs.\n")
	b.WriteString("func Shipped() []string {\n")
	b.WriteString("\treturn append([]string(nil), shipped...)\n")
	b.WriteString("}\n")
	return format.Source([]byte(b.String()))
}

func (v *validator) validateConfigurability(f *Feature) {
	if f.Configurability == nil {
		return
	}
	c := f.Configurability
	if c.CostAffecting {
		v.requireConfig(f, "effective_value_visible", c.EffectiveValueVisible)
		v.requireConfig(f, "audit_events", c.AuditEvents)
		v.requireConfig(f, "undo", c.Undo)
	}
	if c.SecurityAffecting {
		v.requireConfig(f, "per_resource_override", c.PerResourceOverride)
		v.requireConfig(f, "effective_value_visible", c.EffectiveValueVisible)
		v.requireConfig(f, "audit_events", c.AuditEvents)
		v.requireConfig(f, "undo", c.Undo)
	}
}

// validateExamples parses every example document and runs the full GraphQL
// validation rules against schema.graphql, so selections, arguments, enum
// values, and literal types must all match the live schema. Examples are
// validated whatever the feature's status because they render on public pages.
func (v *validator) validateExamples(f *Feature) {
	for _, ex := range f.Examples {
		_, errs := gqlparser.LoadQueryWithRules(v.schema, ex.Query, nil)
		for _, e := range errs {
			where := ""
			if len(e.Locations) > 0 {
				where = fmt.Sprintf("line %d:%d: ", e.Locations[0].Line, e.Locations[0].Column)
			}
			v.errf("%s: example %q does not validate against schema.graphql: %s%s", f.Slug, ex.Title, where, e.Message)
		}
	}
}

func (v *validator) requireConfig(f *Feature, field, value string) {
	if strings.TrimSpace(value) == "" {
		v.errf("%s: configurability.%s must be set", f.Slug, field)
	}
}

func (v *validator) loadSchema() error {
	path := filepath.Join(v.repoRoot, "pkg", "graphql", "schema.graphql")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	schema, gqlErr := gqlparser.LoadSchema(&ast.Source{Name: "schema.graphql", Input: string(data)})
	if gqlErr != nil {
		return gqlErr
	}
	v.schema = schema
	v.schemaMutations = parseTypeBlock(string(data), "Mutation")
	v.schemaQueries = parseTypeBlock(string(data), "Query")
	v.schemaSubscriptions = parseTypeBlock(string(data), "Subscription")
	v.schemaFields = parseObjectFields(string(data))
	return nil
}

// parseTypeBlock extracts top-level field names from `type <name> { ... }` blocks.
// Handles `extend type` blocks and multiple non-contiguous declarations.
// Top-level fields are indented with exactly two spaces in schema.graphql;
// argument names within field declarations are indented four or more, so
// requiring the two-space anchor avoids matching nested args as fields.
var (
	fieldRe     = regexp.MustCompile(`(?m)^  ([a-z][A-Za-z0-9_]*)\s*[(:]`)
	docstringRe = regexp.MustCompile(`(?s)"""(.*?)"""`)
)

func parseTypeBlock(schema, typeName string) map[string]bool {
	out := map[string]bool{}
	headerRe := regexp.MustCompile(`(?m)^\s*(extend\s+)?type\s+` + regexp.QuoteMeta(typeName) + `\b[^{]*\{`)
	for _, idx := range headerRe.FindAllStringIndex(schema, -1) {
		body, ok := extractBraceBlock(schema, idx[1]-1)
		if !ok {
			continue
		}
		// Strip docstrings so field-shaped lines inside descriptions don't get
		// matched (e.g. "viewers continue (possibly with...)" inside a """...""").
		body = docstringRe.ReplaceAllString(body, "")
		for _, m := range fieldRe.FindAllStringSubmatch(body, -1) {
			out[m[1]] = true
		}
	}
	return out
}

func parseObjectFields(schema string) map[string]bool {
	out := map[string]bool{}
	headerRe := regexp.MustCompile(`(?m)^\s*(extend\s+)?type\s+([A-Za-z][A-Za-z0-9_]*)\b[^{]*\{`)
	for _, m := range headerRe.FindAllStringSubmatchIndex(schema, -1) {
		typeName := schema[m[4]:m[5]]
		body, ok := extractBraceBlock(schema, m[1]-1)
		if !ok {
			continue
		}
		body = docstringRe.ReplaceAllString(body, "")
		for _, field := range fieldRe.FindAllStringSubmatch(body, -1) {
			out[typeName+"."+field[1]] = true
		}
	}
	return out
}

// extractBraceBlock returns the content between matching braces, starting at the
// position of the opening `{`.
func extractBraceBlock(s string, openIdx int) (string, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '{' {
		return "", false
	}
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[openIdx+1 : i], true
			}
		}
	}
	return "", false
}

var (
	mcpToolNameRe = regexp.MustCompile(`Name:\s*"([a-z][a-z0-9_]*)"`)
	// Match "panic(fmt.Errorf(\"not implemented: <Field> - <fieldName>\"))"
	// in api_gateway/graph/schema.resolvers.go. Captures the GraphQL field
	// name (the lowercase form after the dash).
	resolverStubRe = regexp.MustCompile(`panic\(fmt\.Errorf\("not implemented: [^ ]+ - ([a-z][A-Za-z0-9]*)"\)\)`)
)

// checkResolverStubs scans schema.resolvers.go for gqlgen panic stubs.
// Any surviving stub is a runtime panic for a reachable schema field, so the
// registry validator fails even when the field is not listed as a root
// operation in docs/platform-features.yaml.
func (v *validator) checkResolverStubs(_ *Registry) {
	resolversPath := filepath.Join(v.repoRoot, "api_gateway", "graph", "schema.resolvers.go")
	data, err := os.ReadFile(resolversPath)
	if err != nil {
		// Resolver file is regenerated by `make graphql`; absence isn't fatal
		// for the validator (registry can still be checked) but log it.
		fmt.Fprintf(os.Stderr, "warning: could not read %s for stub check: %v\n", resolversPath, err)
		return
	}
	stubs := map[string]bool{}
	for _, m := range resolverStubRe.FindAllStringSubmatch(string(data), -1) {
		stubs[m[1]] = true
	}
	if len(stubs) == 0 {
		return
	}
	names := make([]string, 0, len(stubs))
	for name := range stubs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v.errf("GraphQL resolver %q is still wired to a not-implemented panic stub in schema.resolvers.go", name)
	}
}

// loadCLICommands collects cobra command tokens from cli/cmd/*.go. Both
// declaration styles are matched: multi-line `Use:   "edge",` and inline
// `&cobra.Command{Use: "update", ...}`. Only the first word of Use matters
// (cobra allows `Use: "update [flags]"`).
var cliUseRe = regexp.MustCompile(`Use:\s*"([a-z][a-z0-9-]*)`)

func (v *validator) loadCLICommands() error {
	dir := filepath.Join(v.repoRoot, "cli", "cmd")
	v.cliCommands = map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		for _, m := range cliUseRe.FindAllStringSubmatch(string(data), -1) {
			v.cliCommands[m[1]] = true
		}
	}
	return nil
}

func (v *validator) loadMCPTools() error {
	dir := filepath.Join(v.repoRoot, "api_gateway", "internal", "mcp", "tools")
	v.mcpTools = map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range mcpToolNameRe.FindAllStringSubmatch(string(data), -1) {
			v.mcpTools[m[1]] = path
		}
	}
	return nil
}

// routeExists checks for a +page.svelte at the route path. Dynamic segments
// in the registry use `:name`; SvelteKit stores them as `[name]`.
func (v *validator) routeExists(route string) bool {
	if !strings.HasPrefix(route, "/") {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(route, "/"), "/")
	for i, s := range segs {
		if rest, ok := strings.CutPrefix(s, ":"); ok {
			segs[i] = "[" + rest + "]"
		}
	}
	dir := filepath.Join(append([]string{v.repoRoot, "website_application", "src", "routes"}, segs...)...)
	for _, name := range []string{"+page.svelte", "+page.server.ts", "+page.ts"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func (v *validator) docsPageExists(page string) bool {
	return fileExists(filepath.Join(v.repoRoot, "website_docs", "src", "content", "docs", page))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func findRepoRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	for {
		if fileExists(filepath.Join(dir, "go.work")) || fileExists(filepath.Join(dir, "Makefile")) && fileExists(filepath.Join(dir, "pkg", "graphql", "schema.graphql")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find repo root from %s", cwd)
		}
		dir = parent
	}
}

func (v *validator) errf(format string, args ...any) {
	v.errors = append(v.errors, fmt.Sprintf(format, args...))
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "registry: "+format+"\n", args...)
	os.Exit(1)
}
