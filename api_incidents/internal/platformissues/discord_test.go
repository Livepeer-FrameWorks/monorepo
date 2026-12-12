package platformissues

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"
)

func TestDiscordIssueUsesExpectedHostAndNoUnconfiguredFallback(t *testing.T) {
	for _, raw := range []string{
		"", "/api/webhooks/123456789012345678/token",
		"https://discord.com.evil.test/api/webhooks/123456789012345678/token",
		"https://user@discord.com/api/webhooks/123456789012345678/token",
		"https://discord.com/api/webhooks/123456789012345678/token?thread_id=1",
	} {
		if id, _ := webhookTarget(raw); id != "" {
			t.Fatalf("accepted webhook target %q", raw)
		}
	}
	id, target := webhookTarget("https://discord.com/api/webhooks/123456789012345678/token")
	if id != "123456789012345678" || target.Path != "/api/v10/webhooks/123456789012345678/token" {
		t.Fatalf("wrong Discord target: %q, %v", id, target)
	}
}

func TestDiscordRateLimitAndUnicodeEmbedLimit(t *testing.T) {
	resp := &http.Response{
		Header: http.Header{"Retry-After": {"32.5"}},
		Body:   io.NopCloser(strings.NewReader("{}")),
	}
	if delay := rateLimitDelay(resp); delay != 32500*time.Millisecond {
		t.Fatalf("retry delay = %v", delay)
	}
	text := strings.Repeat("😀", 3000)
	if got := limitDiscordText(text, 4096); got != text[:2048*4] {
		t.Fatal("embed content did not fit the Discord character limit")
	}
	embed := issueEmbed(&pb.PlatformIssueContent{Status: "identified", Title: "Recordings"}, "public-id", "https://frameworks.test/", false)
	if embed.URL != "https://frameworks.test/status#issue-public-id" {
		t.Fatalf("status URL = %q", embed.URL)
	}
}
