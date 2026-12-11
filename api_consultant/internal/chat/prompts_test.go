package chat

import (
	"strings"
	"testing"
)

// A streamer who wants to go live from a browser is sent to the dashboard
// studio and its guide; the SDK packages are for building ingest into an app.
func TestSystemPromptRoutesBrowserGoLiveToTheDashboardStudio(t *testing.T) {
	for _, want := range []string{
		"https://chartroom.frameworks.network/go-live",
		"/go-live?stream=<stream id>",
		"https://logbook.frameworks.network/builders/go-live-browser/",
		"Go Live in the dashboard for browser ingest",
	} {
		if !strings.Contains(SystemPrompt, want) {
			t.Errorf("system prompt does not contain %q", want)
		}
	}
}

// A question about the user's own upload, stream or recording is answered from
// a lookup of that resource, not from a knowledge search or a guess.
func TestSystemPromptLooksUpTheUsersOwnResourceFirst(t *testing.T) {
	for _, want := range []string{
		"look the resource up first",
		"get_vod_asset",
		"list_vod_assets",
		"Never say you cannot see processing state",
	} {
		if !strings.Contains(SystemPrompt, want) {
			t.Errorf("system prompt does not contain %q", want)
		}
	}
}

// A failed VOD upload has its own decision tree that starts from the asset's
// recorded status and error_message.
func TestSystemPromptHasVODProcessingFailureTree(t *testing.T) {
	start := strings.Index(SystemPrompt, "VOD upload / processing failed:")
	if start < 0 {
		t.Fatal("system prompt has no VOD upload / processing failed decision tree")
	}
	tree := SystemPrompt[start:]
	if end := strings.Index(tree, "\n\n"); end >= 0 {
		tree = tree[:end]
	}
	for _, want := range []string{"get_vod_asset", "error_message", "processing_wait_reason", "best_guess"} {
		if !strings.Contains(tree, want) {
			t.Errorf("VOD failure tree does not mention %q:\n%s", want, tree)
		}
	}
}

// Docs mode lists the VOD lookups among its read-only tools.
func TestDocsPromptListsVODLookups(t *testing.T) {
	for _, want := range []string{"get_vod_asset", "list_vod_assets"} {
		if !strings.Contains(DocsSystemPromptSuffix, want) {
			t.Errorf("docs prompt suffix does not list %q", want)
		}
	}
}

func TestSystemPromptChecksLiveEvidenceForPlatformProblems(t *testing.T) {
	start := strings.Index(SystemPrompt, "Platform or local problem:")
	if start < 0 {
		t.Fatal("system prompt has no platform triage decision tree")
	}
	tree := SystemPrompt[start:]
	if end := strings.Index(tree, "\n\n"); end >= 0 {
		tree = tree[:end]
	}
	for _, want := range []string{"networkStatus", "list_incidents", "region and time", "Scope unknown", "catalog status describes processing"} {
		if !strings.Contains(tree, want) {
			t.Errorf("platform triage does not mention %q", want)
		}
	}
}
