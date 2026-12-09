package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateEnforcementRejectsUnknownGatesMissingFieldsAndEnforcers(t *testing.T) {
	root := t.TempDir()
	for _, def := range enforcementGates {
		for _, enforcer := range def.Enforcers {
			path := filepath.Join(root, filepath.FromSlash(enforcer))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("package x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	fields := map[string]bool{}
	for _, def := range enforcementGates {
		fields[def.CapabilitiesField] = true
	}
	reg := &Registry{Features: []Feature{{Slug: "tenant", EnforcedBy: []string{"custom-domain"}}}}

	v := &validator{repoRoot: root, schemaFields: fields}
	v.validateEnforcement(reg)
	if len(v.errors) != 0 {
		t.Fatalf("complete gate set rejected: %v", v.errors)
	}

	reg.Features[0].Subitems = []Feature{{Slug: "branding", EnforcedBy: []string{"custom-branding", "custom-branding"}}}
	delete(fields, "TenantCapabilities.customDomain")
	if err := os.Remove(filepath.Join(root, "api_control", "internal", "grpc", "media_retention.go")); err != nil {
		t.Fatal(err)
	}
	v = &validator{repoRoot: root, schemaFields: fields}
	v.validateEnforcement(reg)
	joined := strings.Join(v.errors, "\n")
	for _, want := range []string{
		`branding: enforced_by gate "custom-branding" is not a known gate`,
		`branding: enforced_by lists "custom-branding" twice`,
		`enforcement gate "custom-domain": capabilities field "TenantCapabilities.customDomain" not found`,
		`enforcement gate "recording-retention": enforcer file "api_control/internal/grpc/media_retention.go" does not exist`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing error %q in:\n%s", want, joined)
		}
	}
}

func TestShippedProductSlugsIncludesShippedSubitemsOnly(t *testing.T) {
	reg := Registry{Features: []Feature{
		{Slug: "playback", Status: "shipped", Subitems: []Feature{
			{Slug: "viewer-protocol-selection", Status: "shipped"},
			{Slug: "player-roadmap", Status: "roadmap"},
		}},
		{Slug: "processing", Status: "partial", Subitems: []Feature{{Slug: "ai", Status: "shipped"}}},
	}}
	got := strings.Join(shippedProductSlugs(reg), ",")
	if got != "ai,playback,viewer-protocol-selection" {
		t.Fatalf("shipped slugs = %s", got)
	}
}

func TestValidateFeatureRejectsExamplesThatDoNotValidateAgainstSchema(t *testing.T) {
	root := t.TempDir()
	schemaPath := filepath.Join(root, "pkg", "graphql", "schema.graphql")
	if err := os.MkdirAll(filepath.Dir(schemaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	sdl := `
schema { query: Query mutation: Mutation }
enum NodeMode { NORMAL DRAINING }
input TestAccessInput { playbackId: String! viewerToken: String }
type AccessResult { allowed: Boolean! reason: String }
type Node { nodeId: ID! mode: NodeMode! }
type Query { node(id: ID!): Node }
type Mutation {
  testPlaybackAccess(input: TestAccessInput!): AccessResult!
  setNodeMode(nodeId: ID!, mode: NodeMode!): Node
}
`
	if err := os.WriteFile(schemaPath, []byte(sdl), 0o644); err != nil {
		t.Fatal(err)
	}
	v := &validator{repoRoot: root}
	if err := v.loadSchema(); err != nil {
		t.Fatal(err)
	}

	valid := Feature{Slug: "access", Status: "shipped", Examples: []Example{
		{Title: "placeholder strings validate", Query: `mutation TestJWT { testPlaybackAccess(input: { playbackId: "<playback-id>", viewerToken: "eyJ..." }) { allowed reason } }`},
		{Title: "variables validate", Query: `query N($id: ID!) { node(id: $id) { nodeId mode } }`},
	}}
	v.validateFeature(&valid)
	for _, e := range v.errors {
		if strings.Contains(e, "example") {
			t.Fatalf("valid examples rejected: %v", v.errors)
		}
	}

	v.errors = nil
	invalid := Feature{Slug: "nodes", Status: "shipped", Examples: []Example{
		{Title: "unknown field", Query: `query { node(id: "<node-id>") { nodeId effectiveMode } }`},
		{Title: "wrong argument", Query: `mutation { setNodeMode(input: { nodeId: "<node-id>", mode: DRAINING }) { nodeId } }`},
		{Title: "bad enum", Query: `mutation { setNodeMode(nodeId: "<node-id>", mode: PAUSED) { nodeId } }`},
		{Title: "syntax", Query: `query { node(id: "x") { nodeId }`},
	}}
	v.validateFeature(&invalid)
	joined := strings.Join(v.errors, "\n")
	for _, want := range []string{
		`nodes: example "unknown field" does not validate against schema.graphql: line 1:40: Cannot query field "effectiveMode" on type "Node".`,
		`nodes: example "wrong argument" does not validate against schema.graphql: line 1:12: Unknown argument "input" on field "Mutation.setNodeMode".`,
		`nodes: example "bad enum" does not validate against schema.graphql: line 1:51: Value "PAUSED" does not exist in "NodeMode!" enum.`,
		`nodes: example "syntax" does not validate against schema.graphql: line 1:33: Expected Name, found <EOF>`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing error %q in:\n%s", want, joined)
		}
	}
}
