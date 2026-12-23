package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const skillsDir = "../../../docs/skills"

func served(files skillFiles) map[string][]byte {
	return map[string][]byte{
		"SKILL.md": files.skillMD, "skill.json": files.skillJSON, "heartbeat.md": files.heartbeatMD,
		"mcp.json": files.mcpJSON, "security.txt": files.securityTxt, "llms.txt": files.llmsTxt,
		"robots.txt": files.robotsTxt, "did.json": files.didJSON, "oauth-protected-resource.json": files.oauthPRM,
	}
}

func TestDiscoveryFilesNameTheirOwnDeployment(t *testing.T) {
	files := served(loadSkillFiles(logging.NewLoggerWithService("bridge-test"), skillsDir, "0xabc", discoveryAddresses{
		Gateway: "https://bridge.staging.example.net", Docs: "https://logbook.staging.example.net/",
		Marketing: "https://staging.example.net", AbuseEmail: "abuse@staging.example.net",
	}))
	for name, content := range files {
		if content == nil {
			t.Errorf("%s is not served", name)
		}
		// Vulnerabilities in the software are reported to the project.
		rest := strings.ReplaceAll(string(content), "security@frameworks.network", "")
		if at := strings.Index(rest, "frameworks.network"); at >= 0 {
			t.Errorf("%s still names the hosted platform: %q", name, rest[max(0, at-30):at+18])
		}
	}
	for name, want := range map[string]string{
		"mcp.json":                      `"mcp_endpoint": "https://bridge.staging.example.net/mcp"`,
		"oauth-protected-resource.json": `"authorization_servers": ["https://bridge.staging.example.net"]`,
		"did.json":                      `"id": "did:web:staging.example.net"`,
		"SKILL.md":                      "`*.staging.example.net` domains",
		"llms.txt":                      "https://logbook.staging.example.net/agents/mcp",
		"security.txt":                  "mailto:abuse@staging.example.net",
	} {
		if !strings.Contains(string(files[name]), want) {
			t.Errorf("%s does not contain %s", name, want)
		}
	}
}

func TestDiscoveryFilesAreUnchangedOnTheHostedPlatform(t *testing.T) {
	files := served(loadSkillFiles(logging.NewLoggerWithService("bridge-test"), skillsDir, "{{X402_GAS_WALLET_ADDRESS}}", discoveryAddresses{
		Gateway: "https://bridge.frameworks.network", Docs: "https://logbook.frameworks.network",
		Marketing: "https://frameworks.network", AbuseEmail: "abuse@frameworks.network",
	}))
	for name, content := range files {
		source, err := os.ReadFile(filepath.Join(skillsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(content) != string(source) {
			t.Errorf("%s differs from its source", name)
		}
	}
}

func TestDiscoveryFileNeedingAnUnknownAddressIsNotServed(t *testing.T) {
	files := served(loadSkillFiles(logging.NewLoggerWithService("bridge-test"), skillsDir, "", discoveryAddresses{
		Gateway: "https://bridge.example.net", Marketing: "javascript:alert(1)",
	}))
	for name, content := range files {
		// robots.txt names no address.
		if (content != nil) != (name == "robots.txt") {
			t.Errorf("%s served = %v", name, content != nil)
		}
	}
}

func TestDiscoveryAddressesLeaveOtherNamesAlone(t *testing.T) {
	addresses := discoveryAddresses{Gateway: "http://localhost:18090", Docs: "http://localhost:18090/docs", Marketing: "https://example.net", AbuseEmail: "a@example.net"}
	for in, want := range map[string]string{
		"https://forum.frameworks.network/x":    "https://forum.frameworks.network/x",
		"security@frameworks.network":           "security@frameworks.network",
		"https://frameworks.network.example/":   "https://frameworks.network.example/",
		"see https://frameworks.network.":       "see https://example.net.",
		"https://logbook.frameworks.network/a":  "http://localhost:18090/docs/a",
		"access to bridge.frameworks.network\n": "access to localhost\n",
	} {
		if got, err := addresses.localize(in); err != nil || got != want {
			t.Errorf("localize(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
}
