package mcp

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The address of a deployment this process does not know is never guessed: an
// agent on another cluster would be sent to the hosted platform.
func TestAgentAnswersNameNoOtherDeployment(t *testing.T) {
	ctx, cs := newTestMCPSession(t)

	resource, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "knowledge://sources"})
	if err != nil {
		t.Fatalf("knowledge://sources: %v", err)
	}
	if text := resource.Contents[0].Text; strings.Contains(text, "frameworks.network") || !strings.Contains(text, "MistServer") {
		t.Errorf("knowledge://sources without DOCS_PUBLIC_URL = %s", text)
	}

	prompt, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "self_hosting"})
	if err != nil {
		t.Fatalf("self_hosting: %v", err)
	}
	if text := prompt.Messages[0].Content.(*mcp.TextContent).Text; strings.Contains(text, "frameworks.network") {
		t.Errorf("self_hosting without BRAND_DOMAIN names the hosted platform:\n%s", text)
	}
}

func TestAgentAnswersNameTheirOwnDeployment(t *testing.T) {
	ctx, cs := newTestMCPSession(t, func(cfg *Config) {
		cfg.DocsURL = func() string { return "https://logbook.staging.example.net/" }
		cfg.RootDomain = func() string { return "staging.example.net" }
	})

	resource, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "knowledge://sources"})
	if err != nil {
		t.Fatalf("knowledge://sources: %v", err)
	}
	for _, want := range []string{
		`"https://logbook.staging.example.net/"`,
		`"https://logbook.staging.example.net/sitemap-index.xml"`,
	} {
		if !strings.Contains(resource.Contents[0].Text, want) {
			t.Errorf("knowledge://sources does not contain %s", want)
		}
	}

	prompt, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "self_hosting"})
	if err != nil {
		t.Fatalf("self_hosting: %v", err)
	}
	for _, want := range []string{
		"`{node_label}.{cluster}.staging.example.net`", "`edge-ingest.{tenant}.cdn.staging.example.net`", "`foghorn.staging.example.net`",
	} {
		if !strings.Contains(prompt.Messages[0].Content.(*mcp.TextContent).Text, want) {
			t.Errorf("self_hosting does not contain %s", want)
		}
	}
}
