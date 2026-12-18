package provisioner

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// nginxServerBlocks splits a rendered http-level config into its top-level
// server blocks, in file order.
func nginxServerBlocks(config string) []string {
	var blocks []string
	for rest := config; ; {
		start := strings.Index(rest, "server {\n")
		if start < 0 {
			return blocks
		}
		if start > 0 && rest[start-1] != '\n' {
			rest = rest[start+len("server {\n"):]
			continue
		}
		depth, end := 0, -1
		for i := start; i < len(rest) && end < 0; i++ {
			switch rest[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = i + 1
				}
			}
		}
		if end < 0 {
			return blocks
		}
		blocks = append(blocks, rest[start:end])
		rest = rest[end:]
	}
}

var nginxListenDirective = regexp.MustCompile(`(?m)^    listen (?:\S+:)?(\d+)([^;]*);`)

// nginxEffectiveDefaultServer returns the server block nginx hands a request
// or TLS handshake on the wildcard socket of port when no server_name
// matches: the one marked default_server, else the first one listening there.
func nginxEffectiveDefaultServer(t *testing.T, config string, port int) string {
	t.Helper()
	var first string
	var explicit []string
	for _, block := range nginxServerBlocks(config) {
		for _, m := range nginxListenDirective.FindAllStringSubmatch(block, -1) {
			if m[1] != strconv.Itoa(port) || strings.Contains(m[0], "127.0.0.1:") {
				continue
			}
			if first == "" {
				first = block
			}
			if strings.Contains(m[2], "default_server") {
				explicit = append(explicit, block)
			}
		}
	}
	if len(explicit) > 1 {
		t.Fatalf("%d servers claim default_server on :%d:\n%s", len(explicit), port, config)
	}
	if len(explicit) == 1 {
		return explicit[0]
	}
	return first
}

func nginxDefaultServerFixtureMetadata() map[string]any {
	return map[string]any{
		"proxy_sites": []map[string]any{{
			"name":          "bridge",
			"domains":       []string{"bridge.example.com"},
			"upstream":      "127.0.0.1:18000",
			"profile":       "api",
			"tls_bundle_id": "wildcard-example-com",
			"tls_cert_path": "/etc/frameworks/ingress/tls/wildcard-example-com/tls.crt",
			"tls_key_path":  "/etc/frameworks/ingress/tls/wildcard-example-com/tls.key",
			"tls_mode":      "files",
		}},
		"tenant_alias_playback": map[string]any{"root_domain": "example.com", "upstream_port": 18008},
	}
}

func renderNativeNginxSites(t *testing.T, metadata map[string]any) string {
	t.Helper()
	var vars map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, nginxRoleDir+"/defaults/main.yml")), &vars); err != nil {
		t.Fatal(err)
	}
	roleVars, err := nginxRoleVars(context.Background(), nilHost(), ServiceConfig{Port: 18090, Metadata: metadata}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	for k, v := range roleVars {
		vars[k] = v
	}
	vars["nginx_effective_http2_directive_mode"] = "listen_parameter"
	return renderRoleTemplate(t, "nginx/templates/frameworks.conf.j2", vars)
}

// A handshake whose SNI is missing or names no server must not reach the
// tenant-alias catch-all, whose certificate path is empty for every name
// outside its map, and an origin-IP /health probe must not be redirected to
// such a handshake.
func TestNginxUnknownHostsReachExplicitDefaultServers(t *testing.T) {
	configs := map[string]func(t *testing.T, metadata map[string]any) string{
		"docker": func(_ *testing.T, metadata map[string]any) string {
			return renderNginxConfig(80, normalizeProxySites(metadata, "docker"), tenantAliasPlaybackFromMetadata(metadata))
		},
		"native": renderNativeNginxSites,
	}
	fixtures := map[string]func() map[string]any{
		"tls site and tenant alias": nginxDefaultServerFixtureMetadata,
		"tenant alias only": func() map[string]any {
			metadata := nginxDefaultServerFixtureMetadata()
			delete(metadata, "proxy_sites")
			return metadata
		},
		"tls site only": func() map[string]any {
			metadata := nginxDefaultServerFixtureMetadata()
			delete(metadata, "tenant_alias_playback")
			return metadata
		},
	}
	for configName, render := range configs {
		for fixtureName, fixture := range fixtures {
			t.Run(configName+"/"+fixtureName, func(t *testing.T) {
				config := render(t, fixture())

				tls := nginxEffectiveDefaultServer(t, config, 443)
				if tls == "" {
					t.Fatalf("no server listens on :443:\n%s", config)
				}
				if strings.Contains(tls, "ssl_certificate") || !strings.Contains(tls, "ssl_reject_handshake on;") {
					t.Errorf(":443 default server loads a certificate instead of rejecting unknown SNI:\n%s", tls)
				}

				plain := nginxEffectiveDefaultServer(t, config, 80)
				if !strings.Contains(plain, "location = /health {\n        return 204;") {
					t.Errorf(":80 default server does not answer an origin-IP /health probe:\n%s", plain)
				}
				if strings.Contains(plain, "return 308") {
					t.Errorf(":80 default server redirects unknown hosts to HTTPS:\n%s", plain)
				}
			})
		}
	}
}
