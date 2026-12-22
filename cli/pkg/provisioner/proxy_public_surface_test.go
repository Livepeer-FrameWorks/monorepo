package provisioner

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
	"gopkg.in/yaml.v3"
)

func roleDefaultVars(t *testing.T, role string) map[string]any {
	t.Helper()
	var vars map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+role+"/defaults/main.yml")), &vars); err != nil {
		t.Fatal(err)
	}
	return vars
}

// proxyConfigs renders metadata through every reverse-proxy path: nginx and
// Caddy, in docker mode and through the native roles.
func proxyConfigs(t *testing.T, metadata map[string]any) map[string]string {
	t.Helper()
	config := ServiceConfig{Port: 18090, Metadata: metadata}
	nginxVars := roleDefaultVars(t, "nginx")
	roleVars, err := nginxRoleVars(context.Background(), nilHost(), config, RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(nginxVars, roleVars)
	nginxVars["nginx_effective_http2_directive_mode"] = "standalone"
	caddyVars := roleDefaultVars(t, "caddy")
	if roleVars, err = caddyRoleVars(context.Background(), nilHost(), config, RoleBuildHelpers{}); err != nil {
		t.Fatal(err)
	}
	maps.Copy(caddyVars, roleVars)
	docker := normalizeProxySites(metadata, "docker")
	return map[string]string{
		"nginx docker": renderNginxConfig(80, docker, tenantAliasPlaybackFromMetadata(metadata)),
		"nginx native": renderRoleTemplate(t, "nginx/templates/frameworks.conf.j2", nginxVars),
		"caddy docker": renderCaddyfile(docker),
		"caddy native": renderRoleTemplate(t, "caddy/templates/Caddyfile.j2", caddyVars),
	}
}

// A site limited to path prefixes answers 404 itself for every other path.
// Without a location, nginx would serve its built-in document root, and Caddy
// an empty 200.
func TestPathLimitedSiteRefusesOtherPaths(t *testing.T) {
	for name, conf := range proxyConfigs(t, map[string]any{"proxy_sites": []map[string]any{{
		"name": "telemetry", "domains": []string{"telemetry.example.com"}, "upstream": "127.0.0.1:8427",
		"path_prefixes": []string{"/api/v1/write"},
	}}}) {
		want := []string{"location /api/v1/write {", "location / {\n        return 404;\n    }"}
		if strings.HasPrefix(name, "caddy") {
			want = []string{"reverse_proxy /api/v1/write ", "@unrouted not path /api/v1/write\n    respond @unrouted 404\n"}
		}
		for _, w := range want {
			if !strings.Contains(conf, w) {
				t.Errorf("%s: missing %q:\n%s", name, w, conf)
			}
		}
		if regexp.MustCompile(`location / \{\s+proxy_pass`).MatchString(conf) {
			t.Errorf("%s: forwards every path:\n%s", name, conf)
		}
	}
	for name, conf := range proxyConfigs(t, map[string]any{"proxy_sites": []map[string]any{{
		"name": "bridge", "domains": []string{"bridge.example.com"}, "upstream": "127.0.0.1:18000",
	}}}) {
		if strings.Contains(conf, "@unrouted") || strings.Contains(conf, "location / {\n        return 404;") {
			t.Errorf("%s: a catch-all site refuses paths:\n%s", name, conf)
		}
	}
}

// vmauth cannot tell a loopback caller from any other, so its flag, profile
// and reload pages need a key that stays on the host.
func TestVMAuthKeepsItsAdministrativePagesBehindAHostKey(t *testing.T) {
	vars := roleDefaultVars(t, "prometheus_stack")
	vars["prometheus_stack_listen_addrs"] = []string{"127.0.0.1"}
	vars["prometheus_stack_user"], vars["prometheus_stack_group"] = "prometheus", "prometheus"
	vars["vmauth_bin"] = "/usr/local/bin/vmauth"
	unit := renderRoleTemplate(t, "prometheus_stack/templates/vmauth.service.j2", vars)
	for _, flag := range []string{"flagsAuthKey", "pprofAuthKey", "reloadAuthKey"} {
		if !strings.Contains(unit, "-"+flag+"=file:///etc/vmauth/internal-pages.key") {
			t.Errorf("vmauth unit lacks -%s:\n%s", flag, unit)
		}
	}
	tasks := readRepoFile(t, testRolesDir+"prometheus_stack/tasks/vmauth.yml")
	key, unitTask := strings.Index(tasks, "dest: \"{{ vmauth_internal_pages_key_path }}\""), strings.Index(tasks, "src: vmauth.service.j2")
	if key < 0 || key > unitTask {
		t.Errorf("the role must write the key file before the unit that reads it")
	}
}

// Every published site, tenant-alias playback included, refuses the Prometheus
// endpoint of the service behind it.
func TestPublishedSitesRefuseServiceMetrics(t *testing.T) {
	for name, conf := range proxyConfigs(t, credentialPathFixtureMetadata()) {
		// The native role also serves each site on its local plain listener.
		refusal, sites := "    location = %s {\n        return 404;\n    }", 3
		paths := []string{"/metrics", "/metrics/"}
		if strings.HasPrefix(name, "caddy") {
			refusal, sites, paths = "    @private path %s\n    respond @private 404\n", 2, []string{"/metrics /metrics/"}
		}
		for _, path := range paths {
			if got := strings.Count(conf, fmt.Sprintf(refusal, path)); got != sites {
				t.Errorf("%s: %d of %d sites refuse %s:\n%s", name, got, sites, path, conf)
			}
		}
	}
	for _, role := range []string{"nginx", "caddy"} {
		if got := roleDefaultVars(t, role)[role+"_private_paths"]; fmt.Sprint(got) != fmt.Sprint(ingress.PrivatePaths()) {
			t.Errorf("%s role default private paths = %v, want %v from pkg/ingress", role, got, ingress.PrivatePaths())
		}
	}
}
