package notify

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// hostileName is a user-chosen value that tries to mention people, link
// elsewhere and format text in both chat products.
const hostileName = "<@U123> @everyone <!channel> [click](https://evil.example/a_b) <https://evil.example|here> # big `x`"

func chatBody(t *testing.T, render func(message) ([]byte, error)) map[string]any {
	t.Helper()
	raw, err := render(message{
		Headline: "[CRITICAL] " + hostileName, Summary: hostileName,
		Fields: []messageField{{Name: "Cluster", Value: hostileName}}, Link: "https://app.example.test/admin/incidents/1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestDiscordTextCannotMentionLinkOrFormat(t *testing.T) {
	embed := chatBody(t, discordBody)["embeds"].([]any)[0].(map[string]any)
	field := embed["fields"].([]any)[0].(map[string]any)
	for name, raw := range map[string]any{"title": embed["title"], "description": embed["description"], "field": field["value"]} {
		text := raw.(string)
		for _, live := range []string{"<@", "](", "https://", " @everyone", "`x`", " # big"} {
			if strings.Contains(text, live) {
				t.Errorf("%s keeps %q active: %s", name, live, text)
			}
		}
		if plain := strings.ReplaceAll(text, `\`, ""); !strings.Contains(plain, hostileName) {
			t.Errorf("%s lost text: %s", name, text)
		}
	}
	if title := embed["title"].(string); !strings.HasPrefix(title, "[CRITICAL] ") {
		t.Errorf("title = %q, want the severity unescaped", title)
	}
}

func TestSlackTextCannotMentionOrLink(t *testing.T) {
	body := chatBody(t, slackBody)
	if body["parse"] != "none" || body["link_names"] != false {
		t.Errorf("fallback text parsing = %v, %v, want none and false", body["parse"], body["link_names"])
	}
	texts := []string{body["text"].(string)}
	for _, raw := range body["blocks"].([]any) {
		block := raw.(map[string]any)
		objects := []any{}
		if block["type"] == "section" {
			if text, ok := block["text"]; ok {
				objects = append(objects, text)
			}
			if fields, ok := block["fields"].([]any); ok {
				objects = append(objects, fields...)
			}
		}
		for _, object := range objects {
			text := object.(map[string]any)
			if text["type"] == "mrkdwn" && text["verbatim"] != true {
				t.Errorf("mrkdwn text would be scanned for links and names: %v", text)
			}
			texts = append(texts, text["text"].(string))
		}
	}
	if len(texts) != 3 {
		t.Fatalf("checked %d texts, want 3", len(texts))
	}
	for _, text := range texts {
		if strings.ContainsAny(text, "<>") {
			t.Errorf("Slack control characters survive: %s", text)
		}
	}
}

func TestEscapedTextStaysWithinItsLimit(t *testing.T) {
	for name, escape := range map[string]func(string) string{"slack": slackEscape, "discord": discordEscape} {
		got := escapeWithin(strings.Repeat("<", 500), 100, escape)
		if n := utf8.RuneCountInString(got); n > 100 || !strings.HasSuffix(got, "…") {
			t.Errorf("%s: %d characters ending %q", name, n, got[len(got)-6:])
		}
		if body := strings.TrimSuffix(got, "…"); strings.ReplaceAll(body, escape("<"), "") != "" {
			t.Errorf("%s: an escape was cut in half: %s", name, body)
		}
		if got := escapeWithin("plain", 5, escape); got != "plain" {
			t.Errorf("%s: %q, want plain text unchanged", name, got)
		}
	}
}
