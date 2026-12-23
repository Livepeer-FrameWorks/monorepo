package chat

import (
	"strings"
	"testing"
)

var stagingSystemPrompt = SystemPrompt(PublicAddresses{
	WebAppURL: "https://chartroom.staging.example.net/", DocsURL: "https://logbook.staging.example.net", RootDomain: "staging.example.net",
})

// A streamer who wants to go live from a browser is sent to the dashboard
// studio and its guide; the SDK packages are for building ingest into an app.
func TestSystemPromptRoutesBrowserGoLiveToTheDashboardStudio(t *testing.T) {
	for _, want := range []string{
		"(https://chartroom.staging.example.net/go-live, or",
		"/go-live?stream=<stream id>",
		"Link the guide at https://logbook.staging.example.net/builders/go-live-browser/.",
		"Go Live in the dashboard for browser ingest",
	} {
		if !strings.Contains(stagingSystemPrompt, want) {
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
		if !strings.Contains(stagingSystemPrompt, want) {
			t.Errorf("system prompt does not contain %q", want)
		}
	}
}

// A failed VOD upload has its own decision tree that starts from the asset's
// recorded status and error_message.
func TestSystemPromptHasVODProcessingFailureTree(t *testing.T) {
	start := strings.Index(stagingSystemPrompt, "VOD upload / processing failed:")
	if start < 0 {
		t.Fatal("system prompt has no VOD upload / processing failed decision tree")
	}
	tree := stagingSystemPrompt[start:]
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
	start := strings.Index(stagingSystemPrompt, "Platform or local problem:")
	if start < 0 {
		t.Fatal("system prompt has no platform triage decision tree")
	}
	tree := stagingSystemPrompt[start:]
	if end := strings.Index(tree, "\n\n"); end >= 0 {
		tree = tree[:end]
	}
	for _, want := range []string{"networkStatus", "list_incidents", "region and time", "Scope unknown", "catalog status describes processing"} {
		if !strings.Contains(tree, want) {
			t.Errorf("platform triage does not mention %q", want)
		}
	}
}

// An address the deployment did not configure is left out: the hosted
// platform's would send the user to another cluster.
func TestSystemPromptNamesNoOtherDeployment(t *testing.T) {
	system := buildPromptMessages(nil, "how do I go live?", "", "", "")[0].Content
	for _, line := range strings.Split(system, "\n") {
		if strings.Contains(line, "frameworks.network") {
			t.Errorf("system prompt names the hosted platform: %s", line)
		}
	}
}

func TestSystemPromptNamesItsOwnDeploymentsHosts(t *testing.T) {
	for _, want := range []string{
		"- Domain: staging.example.net\n",
		"rtmp://edge-ingest.acme.cdn.staging.example.net/live/{streamKey}",
		"https://foghorn.staging.example.net/hls/{playbackId}/index.m3u8",
	} {
		if !strings.Contains(stagingSystemPrompt, want) {
			t.Errorf("system prompt does not contain %q", want)
		}
	}
	for _, token := range []string{"{web_app}", "{go_live_guide}", "{root_domain}", "frameworks.network"} {
		if strings.Contains(stagingSystemPrompt, token) {
			t.Errorf("system prompt still contains %s", token)
		}
	}
	if unset := SystemPrompt(PublicAddresses{}); !strings.Contains(unset, "in the dashboard (/go-live, or") || strings.Contains(unset, "Link the guide") {
		t.Error("without addresses the prompt must describe Go Live by its path and link no guide")
	}
}
