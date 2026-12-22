package provisioner

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
	"gopkg.in/yaml.v3"
)

const nginxRoleDir = "ansible/collections/ansible_collections/frameworks/infra/roles/nginx"

var nginxCredentialURISamples = map[string]string{
	"/webrtc/sk_live":          "/webrtc/REDACTED",
	"/whip/sk_live":            "/whip/REDACTED",
	"/ingest/sk_live?proto=1":  "/ingest/REDACTED?proto=1",
	"/sk_live.mkv":             "/REDACTED.mkv",
	"/view/sk_live.mkv":        "/view/REDACTED.mkv",
	"/sk_live.webm":            "/REDACTED.webm",
	"/hls/playback/index.m3u8": "/hls/playback/index.m3u8",
	"/INGEST/sk_live":          "/INGEST/REDACTED",
	"//ingest//sk_live":        "//ingest//REDACTED",
	"/ingest/ingest/sk_live":   "/ingest/REDACTED",
	"/%49ngest/sk_live":        "/%49ngest/REDACTED",
	"/play?key=sk_live":        "/play?key=REDACTED",
}

// nginxVariable evaluates a rendered map variable for a request the way Nginx
// does: it evaluates the map's source first, then the first matching regex key
// wins and its value expands the named captures. request holds the variables
// that no map sets.
func nginxVariable(t *testing.T, config, name string, request map[string]string) string {
	t.Helper()
	if value, ok := request[name]; ok {
		return value
	}
	block := regexp.MustCompile(`(?s)map (\$\w+) \` + name + ` \{(.*?)\n\s*\}`).FindStringSubmatch(config)
	if block == nil {
		t.Fatalf("rendered config has no %s map:\n%s", name, config)
	}
	entries := regexp.MustCompile(`"~([^"]+)" "([^"]+)";`).FindAllStringSubmatch(block[2], -1)
	if len(entries) == 0 {
		t.Fatalf("%s map has no regex entries:\n%s", name, block[2])
	}
	value := nginxVariable(t, config, block[1], request)
	for _, e := range entries {
		re := regexp.MustCompile(e[1])
		if m := re.FindStringSubmatchIndex(value); m != nil {
			return string(re.ExpandString(nil, e[2], value, m))
		}
	}
	return value
}

func assertNginxRedactsCredentials(t *testing.T, name, config string) {
	t.Helper()
	for uri, want := range nginxCredentialURISamples {
		if got := nginxVariable(t, config, "$frameworks_logged_uri", map[string]string{"$request_uri": uri}); got != want {
			t.Errorf("%s: %s logged as %s, want %s", name, uri, got, want)
		}
	}
	format := regexp.MustCompile(`(?s)log_format frameworks_redacted (.*?);`).FindStringSubmatch(config)
	if format == nil || !strings.Contains(format[1], `"$host"`) || strings.Contains(format[1], "$http_referer") || strings.Contains(format[1], "$request_uri") {
		t.Fatalf("%s: the access log must name the host and log no raw URI or referrer: %v", name, format)
	}
	referer := map[string]string{"$http_referer": "https://example.com/publish/sk_live?x=1"}
	if got := nginxVariable(t, config, "$frameworks_logged_referer", referer); got != "https://example.com/publish/REDACTED" {
		t.Errorf("%s: referrer logged as %s", name, got)
	}
}

func TestRenderNginxRootConfigRedactsPublishingCredentials(t *testing.T) {
	assertNginxRedactsCredentials(t, "docker", renderNginxRootConfig("/etc/nginx/conf.d/frameworks.conf"))
}

func TestNativeNginxRootTemplateRedactsPublishingCredentials(t *testing.T) {
	var vars map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, nginxRoleDir+"/defaults/main.yml")), &vars); err != nil {
		t.Fatal(err)
	}
	vars["nginx_worker_user"] = "nginx"
	vars["nginx_module_includes"] = []string{}
	vars["nginx_effective_http_include_path"] = "/fixture/sites.conf"
	assertNginxRedactsCredentials(t, "native", renderRoleTemplate(t, "nginx/templates/nginx.conf.j2", vars))
}

// The CLI passes the pkg/ingress maps. The role defaults serve standalone and
// molecule runs and must not drift from them.
func TestNginxRoleLogMapsMatchIngress(t *testing.T) {
	vars, err := nginxRoleVars(context.Background(), nilHost(), ServiceConfig{}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	defaults := roleDefaultVars(t, "nginx")
	for name, want := range map[string][]ingress.NginxMapEntry{
		"nginx_credential_uri_map": ingress.NginxCredentialURIMap(),
		"nginx_stream_key_map":     ingress.NginxStreamKeyMap(),
	} {
		if got := vars[name]; fmt.Sprint(got) != fmt.Sprint(nginxMapVar(want)) {
			t.Errorf("CLI passes %s = %v, want %v", name, got, want)
		}
		if got := defaults[name]; fmt.Sprint(got) != fmt.Sprint(nginxMapVar(want)) {
			t.Errorf("role default %s = %v, want %v", name, got, want)
		}
	}
	if template := readRepoFile(t, nginxRoleDir+"/templates/nginx.conf.j2"); strings.Contains(template, "REDACTED") {
		t.Fatalf("nginx.conf.j2 hard-codes a redaction pattern instead of using the role's maps:\n%s", template)
	}
}

// credentialPathFixtureMetadata is a catch-all Foghorn site, a site that
// declares /whip/ itself, and tenant-alias playback.
func credentialPathFixtureMetadata() map[string]any {
	return map[string]any{
		"proxy_sites": []map[string]any{
			{"name": "foghorn", "domains": []string{"foghorn.example.com"}, "upstream": "127.0.0.1:18008", "profile": "api"},
			{"name": "whip", "domains": []string{"whip.example.com"}, "upstream": "127.0.0.1:18009", "profile": "api", "path_prefixes": []string{"/whip/"}},
		},
		"tenant_alias_playback": map[string]any{"root_domain": "example.com", "upstream_port": 18008},
	}
}

func assertCredentialPathErrorLogsDiscarded(t *testing.T, name, config string, carvedPerPrefix int) {
	t.Helper()
	for _, prefix := range []string{"/ingest/", "/webrtc/", "/whip/"} {
		carved := "    location ^~ " + prefix + " {\n        error_log /dev/null crit;\n"
		// Another case of the prefix reaches no upstream, whose failures the
		// error log would record with the full request line.
		if got := strings.Count(config, "    location ~* ^"+prefix+" {\n        return 404;\n    }\n"); got != carvedPerPrefix {
			t.Errorf("%s: %d locations refuse other cases of %s, want %d:\n%s", name, got, prefix, carvedPerPrefix, config)
		}
		if got := strings.Count(config, carved); got != carvedPerPrefix {
			t.Errorf("%s: %d carved %s locations discard their error log, want %d:\n%s", name, got, prefix, carvedPerPrefix, config)
		}
	}
	if declared := "    location /whip/ {\n        error_log /dev/null crit;\n"; !strings.Contains(config, declared) {
		t.Errorf("%s: a site declaring /whip/ must discard that location's error log:\n%s", name, config)
	}
}

// Catch-all site and tenant-alias playback each carve every credential
// prefix; the /whip/-only site declares its own location instead.
func TestNginxCredentialPathLocationsCoverEveryIngressPrefix(t *testing.T) {
	metadata := credentialPathFixtureMetadata()
	docker := renderNginxConfig(80, normalizeProxySites(metadata, "docker"), tenantAliasPlaybackFromMetadata(metadata))
	assertCredentialPathErrorLogsDiscarded(t, "docker", docker, 2)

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
	vars["nginx_effective_http2_directive_mode"] = "standalone"
	native := renderRoleTemplate(t, "nginx/templates/frameworks.conf.j2", vars)
	assertCredentialPathErrorLogsDiscarded(t, "native", native, 2)
}

func TestNginxRoleCredentialPathPrefixesMatchIngress(t *testing.T) {
	want := ingress.CredentialPathPrefixes()
	vars, err := nginxRoleVars(context.Background(), nilHost(), ServiceConfig{}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	if got, ok := vars["nginx_credential_path_prefixes"].([]string); !ok || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("nginx_credential_path_prefixes = %#v, want %v", vars["nginx_credential_path_prefixes"], want)
	}
	var defaults struct {
		Prefixes []string `yaml:"nginx_credential_path_prefixes"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, nginxRoleDir+"/defaults/main.yml")), &defaults); err != nil {
		t.Fatal(err)
	}
	if strings.Join(defaults.Prefixes, ",") != strings.Join(want, ",") {
		t.Fatalf("nginx role default credential prefixes = %v, want %v from pkg/ingress", defaults.Prefixes, want)
	}
	if template := readRepoFile(t, nginxRoleDir+"/templates/frameworks.conf.j2"); strings.Contains(template, "'/webrtc") || strings.Contains(template, "'/ingest") {
		t.Fatalf("frameworks.conf.j2 hard-codes credential prefixes instead of using nginx_credential_path_prefixes")
	}
}
