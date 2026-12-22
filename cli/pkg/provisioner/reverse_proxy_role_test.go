package provisioner

import (
	"context"
	"os"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
)

func TestReverseProxyComposeVarsRendersNginxConfigMount(t *testing.T) {
	vars, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{}, ServiceConfig{
		Mode:  "docker",
		Image: "nginx:alpine",
		Port:  18090,
		Metadata: map[string]any{"proxy_sites": []map[string]any{{
			"domains":  []string{"bridge.example.com"},
			"upstream": "127.0.0.1:18000",
		}}},
	})
	if err != nil {
		t.Fatalf("reverseProxyComposeVars: %v", err)
	}
	compose := vars["compose_stack_compose_content"].(string)
	if !strings.Contains(compose, `"18090:80"`) {
		t.Fatalf("compose did not map host port to container port 80:\n%s", compose)
	}
	files := decodedComposeFilesAny(t, vars)
	rootConf := files["nginx.conf"].(string)
	conf := files["frameworks.conf"].(string)
	for _, want := range []string{
		`extra_hosts:`,
		`"18090:80"`,
		`ulimits:`,
		`./nginx.conf:/etc/nginx/nginx.conf:ro`,
		"server_name bridge.example.com;",
		"proxy_pass http://host.docker.internal:18000;",
		"include /etc/nginx/conf.d/frameworks.conf;",
		"client_max_body_size 16m;",
		"client_body_timeout 60s;",
		"send_timeout 60s;",
		"proxy_request_buffering on;",
		"proxy_buffering on;",
		"proxy_buffer_size 32k;",
		"proxy_buffers 8 32k;",
		"proxy_busy_buffers_size 64k;",
		"proxy_set_header Upgrade $http_upgrade;",
		"proxy_read_timeout 300s;",
		"proxy_send_timeout 300s;",
		"worker_processes auto;",
		"worker_connections 16384;",
	} {
		if !strings.Contains(compose+conf+rootConf, want) {
			t.Fatalf("docker nginx output missing %q:\ncompose:\n%s\nroot:\n%s\nconfig:\n%s", want, compose, rootConf, conf)
		}
	}
}

// Bridge answers only on loopback and the host's WireGuard address. A docker
// proxy reaches host loopback services through the Docker gateway, where Bridge
// does not listen, so its Bridge sites go to the WireGuard address instead;
// every other site keeps the gateway.
func TestDockerProxyReachesMeshOnlyServicesOnTheWireguardAddress(t *testing.T) {
	sites := []map[string]any{
		{"name": "bridge", "domains": []string{"bridge.example.com"}, "upstream": "127.0.0.1:18000", "mesh_only": true, "backup_upstreams": []string{"10.88.0.2:18000"}},
		{"name": "foghorn", "domains": []string{"foghorn.example.com"}, "upstream": "127.0.0.1:18008"},
	}
	for _, proxy := range []string{"nginx", "caddy"} {
		vars, err := reverseProxyComposeVars(proxy, 18090, inventory.Host{Name: "regional-1", WireguardIP: "10.88.0.1"}, ServiceConfig{
			Mode: "docker", Image: proxy + ":test", Port: 18090,
			Metadata: map[string]any{"proxy_sites": sites},
		})
		if err != nil {
			t.Fatalf("%s: %v", proxy, err)
		}
		var conf string
		for _, content := range decodedComposeFilesAny(t, vars) {
			if text, ok := content.(string); ok {
				conf += text
			}
		}
		if strings.Contains(conf, "host.docker.internal:18000") || !strings.Contains(conf, "10.88.0.1:18000") {
			t.Fatalf("%s: Bridge site must go to the WireGuard address, not the Docker gateway:\n%s", proxy, conf)
		}
		if !strings.Contains(conf, "host.docker.internal:18008") {
			t.Fatalf("%s: a site that listens on every interface keeps the Docker gateway:\n%s", proxy, conf)
		}
	}

	_, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{Name: "regional-1"}, ServiceConfig{
		Mode: "docker", Image: "nginx:test", Port: 18090,
		Metadata: map[string]any{"proxy_sites": sites},
	})
	if err == nil || !strings.Contains(err.Error(), "bridge") || !strings.Contains(err.Error(), "wireguard") {
		t.Fatalf("err = %v; a docker proxy on a host without a WireGuard address cannot reach Bridge and must refuse", err)
	}
}

// A Compose-deployed Foghorn publishes on loopback and the WireGuard address,
// not on the Docker gateway, so docker-mode nginx's tenant-alias playback goes
// to the WireGuard address; a host-native Foghorn keeps the gateway.
func TestDockerNginxTenantAliasPlaybackReachesComposeFoghornOnWireguard(t *testing.T) {
	render := func(meshOnly bool, host inventory.Host) (string, error) {
		vars, err := reverseProxyComposeVars("nginx", 18090, host, ServiceConfig{
			Mode: "docker", Image: "nginx:test", Port: 18090,
			Metadata: map[string]any{"tenant_alias_playback": map[string]any{
				"root_domain": "example.com", "upstream_port": 18008, "mesh_only": meshOnly,
			}},
		})
		if err != nil {
			return "", err
		}
		var conf string
		for _, content := range decodedComposeFilesAny(t, vars) {
			if text, ok := content.(string); ok {
				conf += text
			}
		}
		return conf, nil
	}
	host := inventory.Host{Name: "regional-1", WireguardIP: "10.88.0.1"}
	conf, err := render(true, host)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf, "host.docker.internal:18008") || !strings.Contains(conf, "10.88.0.1:18008") {
		t.Fatalf("tenant-alias playback must reach a Compose Foghorn on the WireGuard address:\n%s", conf)
	}
	conf, err = render(false, host)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, "host.docker.internal:18008") {
		t.Fatalf("tenant-alias playback to a native Foghorn keeps the Docker gateway:\n%s", conf)
	}
	if _, err := render(true, inventory.Host{Name: "regional-1"}); err == nil || !strings.Contains(err.Error(), "wireguard") {
		t.Fatalf("err = %v; without a WireGuard address docker nginx cannot reach a Compose Foghorn and must refuse", err)
	}
}

func TestRenderCaddyfileRestrictsMediaIngestAndOverwritesForwardingHeaders(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains: []string{"livepeer.example.com"}, Upstream: "127.0.0.1:8935", Profile: "media_ingest",
	}})
	for _, want := range []string{
		"@media_ingest_health {", "path /healthz", "method GET HEAD", "reverse_proxy @media_ingest_health 127.0.0.1:8935",
		"@media_ingest {", "path /live /live/*", "method POST PUT",
		"reverse_proxy @media_ingest 127.0.0.1:8935 {",
		"header_up X-Real-IP {remote_host}", "header_up X-Forwarded-For {remote_host}", "respond 404",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("Caddy media ingest config missing %q:\n%s", want, content)
		}
	}
}

func TestReverseProxyComposeVarsRendersTLSMountsAndHTTPSPort(t *testing.T) {
	vars, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{}, ServiceConfig{
		Mode:  "docker",
		Image: "nginx:alpine",
		Port:  80,
		Metadata: map[string]any{"proxy_sites": []map[string]any{{
			"domains":       []string{"bridge.example.com"},
			"upstream":      "localhost:18000",
			"tls_cert_path": "/etc/frameworks/certs/bridge.crt",
			"tls_key_path":  "/etc/frameworks/certs/bridge.key",
		}}},
	})
	if err != nil {
		t.Fatalf("reverseProxyComposeVars: %v", err)
	}
	compose := vars["compose_stack_compose_content"].(string)
	files := decodedComposeFilesAny(t, vars)
	conf := files["frameworks.conf"].(string)
	for _, want := range []string{
		`"80:80"`,
		`"443:443"`,
		`/etc/frameworks/certs:/etc/frameworks/certs:ro`,
		`listen 443 ssl;`,
		`http2 on;`,
		`ssl_certificate /etc/frameworks/certs/bridge.crt;`,
		`proxy_pass http://host.docker.internal:18000;`,
	} {
		if !strings.Contains(conf, want) {
			if !strings.Contains(compose, want) {
				t.Fatalf("docker TLS output missing %q:\ncompose:\n%s\nconfig:\n%s", want, compose, conf)
			}
		}
	}
}

func TestReverseProxyComposeVarsAppliesMediaIngestProfile(t *testing.T) {
	vars, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{}, ServiceConfig{
		Mode:  "docker",
		Image: "nginx:alpine",
		Port:  18090,
		Metadata: map[string]any{"proxy_sites": []map[string]any{{
			"domains":  []string{"livepeer.example.com"},
			"upstream": "127.0.0.1:18060",
			"profile":  "media_ingest",
		}}},
	})
	if err != nil {
		t.Fatalf("reverseProxyComposeVars: %v", err)
	}
	files := decodedComposeFilesAny(t, vars)
	conf := files["frameworks.conf"].(string)
	for _, want := range []string{
		"location = /healthz {",
		"limit_except GET HEAD { deny all; }",
		"location ^~ /live/ {",
		"limit_except POST PUT { deny all; }",
		"proxy_set_header X-Forwarded-For $remote_addr;",
		"client_max_body_size 512m;",
		"client_body_timeout 900s;",
		"send_timeout 900s;",
		"proxy_request_buffering off;",
		"proxy_buffering off;",
		"proxy_buffer_size 32k;",
		"proxy_buffers 8 32k;",
		"proxy_busy_buffers_size 64k;",
		"proxy_read_timeout 900s;",
		"proxy_send_timeout 900s;",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("docker nginx media ingest config missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;") || strings.Contains(conf, "location / {") || strings.Contains(conf, "/runtime-config.js") {
		t.Fatalf("media ingest must neither trust an incoming forwarding chain nor proxy arbitrary paths:\n%s", conf)
	}
}

// Tenant-alias playback (docker parity): the SNI map, the :80 redirect, the
// variable-cert :443 catch-all, and the tenant-alias cert dir mount must all
// render from the tenant_alias_playback metadata.
func TestReverseProxyComposeVarsRendersTenantAliasPlayback(t *testing.T) {
	vars, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{}, ServiceConfig{
		Mode:  "docker",
		Image: "nginx:alpine",
		Port:  80,
		Metadata: map[string]any{"tenant_alias_playback": map[string]any{
			"service_label": "foghorn",
			"zone_label":    "cdn",
			"root_domain":   "frameworks.network",
			"upstream_port": 18008,
		}},
	})
	if err != nil {
		t.Fatalf("reverseProxyComposeVars: %v", err)
	}
	compose := vars["compose_stack_compose_content"].(string)
	files := decodedComposeFilesAny(t, vars)
	conf := files["frameworks.conf"].(string)
	for _, want := range []string{
		`map $ssl_server_name $fw_tenant_alias_bundle {`,
		`include /etc/frameworks/ingress/tls/tenant-alias/nginx.map;`,
		`server_name ~^foghorn\.[a-z0-9][a-z0-9-]*\.cdn\.frameworks\.network$;`,
		`return 308 https://$host$request_uri;`,
		`ssl_certificate /etc/frameworks/ingress/tls/tenant-alias/$fw_tenant_alias_bundle/tls.crt;`,
		`ssl_certificate_key /etc/frameworks/ingress/tls/tenant-alias/$fw_tenant_alias_bundle/tls.key;`,
		`proxy_pass http://host.docker.internal:18008;`,
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("tenant-alias docker config missing %q:\n%s", want, conf)
		}
	}
	for _, want := range []string{
		`"443:443"`,
		`/etc/frameworks/ingress/tls/tenant-alias:/etc/frameworks/ingress/tls/tenant-alias:ro`,
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("tenant-alias compose missing %q:\n%s", want, compose)
		}
	}
	bridge, ok := vars["compose_stack_tenant_alias_ingress"].(map[string]any)
	if !ok || bridge["container_name"] != "frameworks-nginx" || bridge["applied_path"] != ingress.TenantAliasAppliedPath {
		t.Fatalf("Docker proxy omitted its automatic apply bridge: %#v", bridge)
	}
	if !strings.Contains(compose, ". /etc/nginx/ingress-readers.sh") {
		t.Fatal("Docker workers are not initialized with the public certificate reader group")
	}
	if _, ok := files["ingress-readers.sh"]; !ok {
		t.Fatal("Docker certificate reader setup was not staged")
	}

}

// Without the metadata key, nothing tenant-alias related renders.
func TestReverseProxyComposeVarsTenantAliasDisabledByDefault(t *testing.T) {
	vars, err := reverseProxyComposeVars("nginx", 18090, inventory.Host{}, ServiceConfig{
		Mode:  "docker",
		Image: "nginx:alpine",
		Port:  18090,
		Metadata: map[string]any{"proxy_sites": []map[string]any{{
			"domains":  []string{"bridge.example.com"},
			"upstream": "127.0.0.1:18000",
		}}},
	})
	if err != nil {
		t.Fatalf("reverseProxyComposeVars: %v", err)
	}
	files := decodedComposeFilesAny(t, vars)
	conf := files["frameworks.conf"].(string)
	if strings.Contains(conf, "fw_tenant_alias_bundle") {
		t.Fatalf("tenant-alias blocks rendered without metadata:\n%s", conf)
	}
}

// Native mode: the metadata key becomes nginx_tenant_alias_playback with
// enabled=true for the Ansible role.
func TestNginxRoleVarsPassesTenantAliasPlayback(t *testing.T) {
	vars, err := nginxRoleVars(context.TODO(), nilHost(), ServiceConfig{
		Port: 18090,
		Metadata: map[string]any{"tenant_alias_playback": map[string]any{
			"service_label": "foghorn",
			"zone_label":    "cdn",
			"root_domain":   "frameworks.network",
			"upstream_port": 18008,
		}},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	tap, ok := vars["nginx_tenant_alias_playback"].(map[string]any)
	if !ok {
		t.Fatalf("nginx_tenant_alias_playback missing: %v", vars)
	}
	if tap["enabled"] != true || tap["root_domain"] != "frameworks.network" || tap["upstream_port"] != 18008 {
		t.Fatalf("nginx_tenant_alias_playback = %v", tap)
	}
}

func TestNginxRoleVarsUsesProxySites(t *testing.T) {
	vars, err := nginxRoleVars(context.TODO(), nilHost(), ServiceConfig{
		Port: 18090,
		Metadata: map[string]any{"proxy_sites": []map[string]any{{
			"domains":       []string{"bridge.example.com"},
			"upstream":      "127.0.0.1:18000",
			"profile":       "api",
			"tls_bundle_id": "bridge-cert",
			"tls_cert_path": "/etc/frameworks/ingress/tls/bridge-cert/tls.crt",
			"tls_key_path":  "/etc/frameworks/ingress/tls/bridge-cert/tls.key",
			"tls_mode":      "files",
		}}},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	sites := vars["nginx_sites"].([]map[string]any)
	if len(sites) != 1 {
		t.Fatalf("nginx_sites len = %d, want 1", len(sites))
	}
	if vars["nginx_http_port"] != 18090 {
		t.Fatalf("nginx_http_port = %v", vars["nginx_http_port"])
	}
	if vars["nginx_public_http_port"] != 80 {
		t.Fatalf("nginx_public_http_port = %v", vars["nginx_public_http_port"])
	}
	if sites[0]["profile"] != "api" {
		t.Fatalf("profile = %v", sites[0]["profile"])
	}
	if sites[0]["tls_bundle_id"] != "bridge-cert" {
		t.Fatalf("tls_bundle_id = %v", sites[0]["tls_bundle_id"])
	}
}

func TestProxySiteMapsPreserveHTTPSUpstreams(t *testing.T) {
	sites := proxySiteMapsForMode(map[string]any{"proxy_sites": []map[string]any{{
		"domains":  []string{"secure.example.com"},
		"upstream": "https://127.0.0.1:18443",
	}}}, "docker")
	if len(sites) != 1 {
		t.Fatalf("sites len = %d, want 1", len(sites))
	}
	if got := sites[0]["upstream"]; got != "https://host.docker.internal:18443" {
		t.Fatalf("upstream = %v", got)
	}
	if got := sites[0]["proxy_pass"]; got != "https://host.docker.internal:18443" {
		t.Fatalf("proxy_pass = %v", got)
	}
}

func TestRenderCaddyfileSupportsTLSAndPathPrefixes(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:      []string{"bridge.example.com"},
		Upstream:     "127.0.0.1:18000",
		PathPrefixes: []string{"/graphql"},
		TLSMode:      "internal",
	}})
	for _, want := range []string{
		"bridge.example.com {",
		"tls internal",
		"reverse_proxy /graphql 127.0.0.1:18000",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("Caddyfile missing %q:\n%s", want, content)
		}
	}
}

func TestRenderCaddyfileNeverCachesRuntimeConfigForCatchAllSites(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:  []string{"chartroom.example.com"},
		Upstream: "127.0.0.1:18001",
	}})

	for _, want := range []string{
		"@runtime_config path /runtime-config.js",
		"header @runtime_config {",
		"Cache-Control \"no-store\"",
		"-Expires",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("Caddyfile runtime config policy missing %q:\n%s", want, content)
		}
	}
}

func TestRenderCaddyfileRuntimeConfigDoesNotWidenRestrictedSites(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:      []string{"bridge.example.com"},
		Upstream:     "127.0.0.1:18000",
		PathPrefixes: []string{"/graphql"},
	}})

	if strings.Contains(content, "runtime_config") || strings.Contains(content, "/runtime-config.js") {
		t.Errorf("restricted site gained runtime config handling:\n%s", content)
	}
}

func TestRenderCaddyfileRewritesHostForHTTPSUpstreams(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:  []string{"secure.example.com"},
		Upstream: "https://127.0.0.1:18443",
	}})
	for _, want := range []string{
		"reverse_proxy https://127.0.0.1:18443 {",
		"header_up Host {upstream_hostport}",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("Caddyfile missing %q:\n%s", want, content)
		}
	}
}

func TestRenderCaddyfileSplitsWWWRedirectAndAddsHSTS(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:     []string{"example.com", "www.example.com"},
		Upstream:    "127.0.0.1:18000",
		TLSMode:     "files",
		TLSCertPath: "/tls/cert.pem",
		TLSKeyPath:  "/tls/key.pem",
	}})
	for _, want := range []string{
		"www.example.com {\n    tls /tls/cert.pem /tls/key.pem\n    redir https://example.com{uri} permanent\n}",
		"example.com {\n    tls /tls/cert.pem /tls/key.pem\n    header Strict-Transport-Security \"max-age=31536000\"",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("Caddyfile missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "example.com, www.example.com {") {
		t.Fatalf("www host should be split out of the main site block:\n%s", content)
	}
}

func TestRenderCaddyfileKeepsWWWForTLSOffSites(t *testing.T) {
	content := renderCaddyfile([]proxySite{{
		Domains:  []string{"example.com", "www.example.com"},
		Upstream: "127.0.0.1:18000",
		TLSMode:  "off",
	}})
	if !strings.Contains(content, "example.com, www.example.com {") {
		t.Fatalf("tls-off site should keep serving www directly:\n%s", content)
	}
	if strings.Contains(content, "redir https://") || strings.Contains(content, "Strict-Transport-Security") {
		t.Fatalf("tls-off site must not gain https redirects or HSTS:\n%s", content)
	}
}

func TestRenderNginxConfigRedirectsHTTPForTLSSites(t *testing.T) {
	content := renderNginxConfig(80, []proxySite{{
		Domains:     []string{"example.com", "www.example.com"},
		Upstream:    "127.0.0.1:18000",
		TLSMode:     "files",
		TLSCertPath: "/tls/cert.pem",
		TLSKeyPath:  "/tls/key.pem",
	}}, nil)
	for _, want := range []string{
		"location = /health {\n        return 204;\n    }",
		"return 308 https://$host$request_uri;",
		"add_header Strict-Transport-Security \"max-age=31536000\" always;",
		"server_name www.example.com;",
		"return 301 https://example.com$request_uri;",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("nginx config missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "server_name example.com www.example.com;") {
		t.Fatalf("www host should be split out of the main server blocks:\n%s", content)
	}
	if strings.Contains(content, "location = / {") {
		t.Fatalf("root path must redirect, not answer health probes:\n%s", content)
	}
}

func TestRenderNginxConfigKeepsHTTPOnlySitesProxying(t *testing.T) {
	content := renderNginxConfig(80, []proxySite{{
		Domains:  []string{"plain.example.com"},
		Upstream: "127.0.0.1:18000",
	}}, nil)
	if !strings.Contains(content, "proxy_pass http://127.0.0.1:18000;") {
		t.Fatalf("http-only site should keep proxying on :80:\n%s", content)
	}
	if strings.Contains(content, "return 308") || strings.Contains(content, "Strict-Transport-Security") {
		t.Fatalf("http-only site must not gain TLS redirect behavior:\n%s", content)
	}
}

func TestNativeNginxTemplatesOwnRootConfigAndRouteProfiles(t *testing.T) {
	content := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/nginx/templates/frameworks.conf.j2")
	for _, want := range []string{
		"nginx_route_profiles",
		"client_max_body_size {{ site.client_max_body_size | default(profile.client_max_body_size) }};",
		"client_body_timeout {{ site.client_body_timeout | default(profile.client_body_timeout) }};",
		"send_timeout {{ site.send_timeout | default(profile.send_timeout) }};",
		"proxy_request_buffering {{ 'on' if site.proxy_request_buffering | default(profile.proxy_request_buffering) else 'off' }};",
		"proxy_buffering {{ 'on' if site.proxy_buffering | default(profile.proxy_buffering) else 'off' }};",
		"proxy_buffer_size {{ site.proxy_buffer_size | default(profile.proxy_buffer_size) }};",
		"proxy_buffers {{ site.proxy_buffers | default(profile.proxy_buffers) }};",
		"proxy_busy_buffers_size {{ site.proxy_busy_buffers_size | default(profile.proxy_busy_buffers_size) }};",
		"proxy_set_header Upgrade $http_upgrade;",
		"proxy_set_header Connection \"upgrade\";",
		"listen {{ nginx_public_http_port }};",
		"return 204;",
		"return 308 https://$host$request_uri;",
		"nginx_effective_http2_directive_mode == 'listen_parameter'",
		"nginx_effective_http2_directive_mode == 'standalone'",
		"proxy_read_timeout {{ site.proxy_read_timeout | default(profile.proxy_read_timeout) }};",
		"proxy_send_timeout {{ site.proxy_send_timeout | default(profile.proxy_send_timeout) }};",
		"media_ingest_health_location(site, profile)",
		"location = /healthz {",
		"limit_except GET HEAD { deny all; }",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("native nginx template missing %q:\n%s", want, content)
		}
	}
	root := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/nginx/templates/nginx.conf.j2")
	for _, want := range []string{
		"worker_processes {{ nginx_worker_processes }};",
		"worker_rlimit_nofile {{ nginx_worker_rlimit_nofile }};",
		"worker_connections {{ nginx_worker_connections }};",
		"server_names_hash_bucket_size {{ nginx_server_names_hash_bucket_size }};",
		"types_hash_max_size {{ nginx_types_hash_max_size }};",
		"types_hash_bucket_size {{ nginx_types_hash_bucket_size }};",
		"include {{ nginx_effective_http_include_path }};",
	} {
		if !strings.Contains(root, want) {
			t.Fatalf("native nginx root template missing %q:\n%s", want, root)
		}
	}
	systemd := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/nginx/templates/nginx-systemd-override.conf.j2")
	if !strings.Contains(systemd, "LimitNOFILE={{ nginx_systemd_limit_nofile }}") {
		t.Fatalf("native nginx systemd override missing LimitNOFILE:\n%s", systemd)
	}
	caddy := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/caddy/templates/Caddyfile.j2")
	for _, want := range []string{"@media_ingest_health", "path /healthz", "method GET HEAD", "reverse_proxy @media_ingest_health"} {
		if !strings.Contains(caddy, want) {
			t.Fatalf("native Caddy template missing %q:\n%s", want, caddy)
		}
	}
}

func TestChatwootComposeTemplateConsumesEnvFile(t *testing.T) {
	content := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/chatwoot/templates/compose.yml.j2")
	if got := strings.Count(content, "env_file:"); got != 2 {
		t.Fatalf("chatwoot compose env_file count = %d, want 2:\n%s", got, content)
	}
	if got := strings.Count(content, "- .env"); got != 2 {
		t.Fatalf("chatwoot compose .env count = %d, want 2:\n%s", got, content)
	}
	for _, want := range []string{
		"host.docker.internal:host-gateway",
		"condition: service_healthy",
		"set -e",
		"Waiting for Redis",
		"Redis.new(url: ENV.fetch(\"REDIS_URL\")).ping",
		"CHATWOOT_INSTALLATION_ONBOARDING",
		"User.count.zero? && Account.count.zero?",
		"exec bundle exec rails s",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("chatwoot compose template missing %q:\n%s", want, content)
		}
	}
	for _, forbidden := range []string{
		"chatwoot-postgres",
		"postgres:16-alpine",
		"chatwoot-postgres-data",
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("chatwoot compose template must not include hidden Postgres sidecar %q:\n%s", forbidden, content)
		}
	}
}

func TestListmonkComposeTemplateConsumesEnvFile(t *testing.T) {
	content := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/listmonk/templates/compose.yml.j2")
	if got := strings.Count(content, "env_file:"); got != 1 {
		t.Fatalf("listmonk compose env_file count = %d, want 1:\n%s", got, content)
	}
	if got := strings.Count(content, "- .env"); got != 1 {
		t.Fatalf("listmonk compose .env count = %d, want 1:\n%s", got, content)
	}
	if !strings.Contains(content, "host.docker.internal:host-gateway") {
		t.Fatalf("listmonk compose template missing host-gateway for native colocated Postgres:\n%s", content)
	}
}

func TestSpecialComposeRoleEntrypointsAreTaggedForCLIProvision(t *testing.T) {
	for _, path := range []string{
		"ansible/collections/ansible_collections/frameworks/infra/roles/chatwoot/tasks/main.yml",
		"ansible/collections/ansible_collections/frameworks/infra/roles/listmonk/tasks/main.yml",
	} {
		content := readRepoFile(t, path)
		if !strings.Contains(content, "name: frameworks.infra.compose_stack") {
			t.Fatalf("%s does not delegate to compose_stack:\n%s", path, content)
		}
		if !strings.Contains(content, "tags: [install, configure, service, validate]") {
			t.Fatalf("%s compose_stack lifecycle include lacks CLI provision tags:\n%s", path, content)
		}
	}
}

func TestSpecialComposeRolesSetSlowFirstBootWaits(t *testing.T) {
	composeInstall := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/compose_stack/tasks/install.yml")
	// TestComposeScriptOptionsAndChanges covers how compose-stack.sh passes its
	// last two arguments to Compose.
	if !strings.Contains(composeInstall, "{{ compose_stack_wait | bool | string | lower }} {{ compose_stack_wait_timeout | int }}") {
		t.Fatalf("compose_stack apply task does not pass the wait timeout to compose-stack.sh:\n%s", composeInstall)
	}

	for _, tc := range []struct {
		name       string
		roleDir    string
		waitVar    string
		startAfter string
	}{
		{name: "chatwoot", roleDir: "chatwoot", waitVar: "chatwoot_wait_timeout: 600", startAfter: "start_period: 300s"},
		{name: "listmonk", roleDir: "listmonk", waitVar: "listmonk_wait_timeout: 300", startAfter: "start_period: 120s"},
	} {
		defaults := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+tc.roleDir+"/defaults/main.yml")
		if !strings.Contains(defaults, tc.waitVar) {
			t.Fatalf("%s defaults missing %q:\n%s", tc.name, tc.waitVar, defaults)
		}
		tasks := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+tc.roleDir+"/tasks/main.yml")
		if !strings.Contains(tasks, "compose_stack_wait_timeout: \"{{ "+tc.roleDir+"_wait_timeout }}\"") {
			t.Fatalf("%s tasks do not forward compose_stack_wait_timeout:\n%s", tc.name, tasks)
		}
		compose := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+tc.roleDir+"/templates/compose.yml.j2")
		if !strings.Contains(compose, tc.startAfter) || !strings.Contains(compose, "retries: 10") {
			t.Fatalf("%s compose healthcheck is too short for first boot:\n%s", tc.name, compose)
		}
	}
}

func TestPrivateerRoleLetsRuntimeRefreshPKIAndBootstrapUnhealthy(t *testing.T) {
	pki := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/privateer/tasks/pki.yml")
	for _, want := range []string{
		"path: /etc/frameworks",
		`mode: "0755"`,
		"ensure runtime service certificate directory",
		"+ '/services'",
		`owner: "{{ privateer_user }}"`,
		"group: frameworks",
		`mode: "2750"`,
		"normalize existing service certificate directories",
		"normalize existing service certificate files",
		`mode: "{{ (item.path | basename == 'tls.key') | ternary('0640', '0644') }}"`,
		"discover stale service certificate lock files",
		"remove stale service certificate lock files",
		".tls.write.lock",
	} {
		if !strings.Contains(pki, want) {
			t.Fatalf("privateer PKI tasks should keep /etc/frameworks traversable and runtime PKI writable; missing %q:\n%s", want, pki)
		}
	}

	unit := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/privateer/templates/privateer.service.j2")
	if !strings.Contains(unit, "SupplementaryGroups=frameworks") {
		t.Fatalf("privateer systemd unit must start with the service-read group for shared PKI:\n%s", unit)
	}
	for _, want := range []string{
		`owner: "{{ privateer_user }}"`,
		`group: "{{ privateer_group }}"`,
	} {
		if strings.Count(pki, want) < 2 {
			t.Fatalf("privateer PKI tasks should make the PKI root and CA bundle privateer-owned; missing %q:\n%s", want, pki)
		}
	}

	validate := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/privateer/tasks/validate.yml")
	for _, want := range []string{
		"status_code: [200, 503]",
		"getent hosts quartermaster.internal",
		"retries: 12",
		"until: privateer_internal_resolution.rc == 0",
	} {
		if !strings.Contains(validate, want) {
			t.Fatalf("privateer validate task missing %q:\n%s", want, validate)
		}
	}
}

func TestSharedFrameworksPKIRolesPreservePrivateerAccess(t *testing.T) {
	goServicePKI := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/go_service/tasks/pki.yml")
	certDirStart := strings.Index(goServicePKI, "- name: Ensure internal gRPC certificate directory")
	certDirEnd := strings.Index(goServicePKI[certDirStart:], "- name: Stat existing bootstrap internal gRPC certificate")
	if certDirStart < 0 || certDirEnd < 0 {
		t.Fatalf("go_service PKI role missing expected internal gRPC certificate directory task:\n%s", goServicePKI)
	}
	certDirTask := goServicePKI[certDirStart : certDirStart+certDirEnd]
	for _, want := range []string{
		"owner: privateer",
		`group: "{{ go_service_group }}"`,
		`mode: "2750"`,
	} {
		if !strings.Contains(certDirTask, want) {
			t.Fatalf("go_service cert directory must be writable by privateer and readable by service group; missing %q:\n%s", want, certDirTask)
		}
	}
	for _, want := range []string{
		"flock -x 9",
		"install -o privateer -g {{ go_service_group | quote }} -m 0644",
		"install -o privateer -g {{ go_service_group | quote }} -m 0640",
		`) 9<"$cert_dir"`,
		"Fail when internal gRPC certificate and key do not match",
	} {
		if !strings.Contains(goServicePKI, want) {
			t.Fatalf("go_service PKI role must install bootstrap cert/key as a locked pair readable by services; missing %q:\n%s", want, goServicePKI)
		}
	}
	// The pair lock is a flock on the cert directory (shared with Privateer's
	// runtime writer); a lock file in the PKI tree is left behind forever.
	if strings.Contains(goServicePKI, ".tls.write.lock") {
		t.Fatalf("go_service PKI role must lock the cert directory, not create .tls.write.lock:\n%s", goServicePKI)
	}

	caDirTask := goServicePKI[:strings.Index(goServicePKI, "- name: Render internal CA trust bundle")]
	for _, forbidden := range []string{
		"owner: root",
		"group: root",
	} {
		if strings.Contains(caDirTask, forbidden) {
			t.Fatalf("go_service CA directory task must preserve existing shared PKI ownership; found %q:\n%s", forbidden, caDirTask)
		}
	}

	chatwootSecret := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/chatwoot/tasks/secret.yml")
	frameworksDirTask := chatwootSecret[:strings.Index(chatwootSecret, "- name: Check for an existing Chatwoot secret key")]
	if !strings.Contains(frameworksDirTask, `mode: "0755"`) {
		t.Fatalf("chatwoot must keep /etc/frameworks traversable for privateer TLS reads:\n%s", frameworksDirTask)
	}
	if strings.Contains(frameworksDirTask, `mode: "0750"`) {
		t.Fatalf("chatwoot must not make /etc/frameworks private to root; privateer needs to read /etc/frameworks/pki/ca.crt:\n%s", frameworksDirTask)
	}
}

func TestServiceBootstrapRolePreservesFailedDesiredStateAndDiagnostics(t *testing.T) {
	tasks := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/service_bootstrap/tasks/main.yml")
	for _, want := range []string{
		"rescue:",
		"preserve failed desired-state file",
		"bootstrap-failed-{{ ansible_facts.date_time.epoch }}.yaml",
		"failed task: {{ ansible_failed_task.name | default('unknown') }}",
		"{{ ansible_failed_result.stdout | default('(no stdout)') }}",
		"{{ ansible_failed_result.stderr | default('(no stderr)') }}",
	} {
		if !strings.Contains(tasks, want) {
			t.Fatalf("service_bootstrap role must preserve failed desired-state and emit command diagnostics; missing %q:\n%s", want, tasks)
		}
	}

	diagnostics := readRepoFile(t, "cli/cmd/cluster_provision.go")
	for _, want := range []string{
		"== service bootstrap failure artifacts ==",
		"/var/lib/frameworks/quartermaster/bootstrap-failed-*.yaml",
	} {
		if !strings.Contains(diagnostics, want) {
			t.Fatalf("quartermaster failure diagnostics must list preserved bootstrap artifacts; missing %q", want)
		}
	}
}

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile("../../../" + path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

func nilHost() inventory.Host {
	return inventory.Host{}
}

func renderSite(site proxySite) string {
	var b strings.Builder
	writeNginxServer(&b, 80, "", site)
	return b.String()
}

// A log policy must not widen what a site routes. Sites restricted to specific
// prefixes must not gain /ingest/ or /webrtc/ locations pointing at an upstream
// that never served them.
func TestNginxCredentialLocationsDoNotWidenRestrictedSites(t *testing.T) {
	out := renderSite(proxySite{
		Name:         "bridge",
		Domains:      []string{"bridge.example.com"},
		Upstream:     "127.0.0.1:18000",
		PathPrefixes: []string{"/graphql"},
	})

	for _, unwanted := range []string{"location ^~ /ingest/", "location ^~ /webrtc/"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("restricted site gained %q:\n%s", unwanted, out)
		}
	}
	if !strings.Contains(out, "location /graphql {") {
		t.Errorf("site lost its own location:\n%s", out)
	}
}

// A catch-all site already routes those paths, so decorating them changes no
// routing — only the error-log sink for the credential-bearing requests.
func TestNginxCredentialLocationsDecorateCatchAllSites(t *testing.T) {
	out := renderSite(proxySite{
		Name:     "foghorn",
		Domains:  []string{"foghorn.example.com"},
		Upstream: "127.0.0.1:18008",
	})

	for _, want := range []string{"location ^~ /ingest/", "location ^~ /webrtc/", "error_log /dev/null crit;"} {
		if !strings.Contains(out, want) {
			t.Errorf("catch-all site missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "location / {") {
		t.Errorf("catch-all location missing:\n%s", out)
	}
}

func TestNginxRuntimeConfigIsNeverCachedForCatchAllSites(t *testing.T) {
	out := renderSite(proxySite{
		Name:     "chartroom",
		Domains:  []string{"chartroom.example.com"},
		Upstream: "127.0.0.1:18001",
	})

	for _, want := range []string{
		"location = /runtime-config.js {",
		"proxy_hide_header Cache-Control;",
		"proxy_hide_header Expires;",
		"add_header Cache-Control \"no-store\" always;",
		"proxy_pass http://127.0.0.1:18001;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runtime config location missing %q:\n%s", want, out)
		}
	}
}

func TestNginxRuntimeConfigDoesNotWidenRestrictedSites(t *testing.T) {
	out := renderSite(proxySite{
		Name:         "bridge",
		Domains:      []string{"bridge.example.com"},
		Upstream:     "127.0.0.1:18000",
		PathPrefixes: []string{"/graphql"},
	})

	if strings.Contains(out, "location = /runtime-config.js") {
		t.Errorf("restricted site gained runtime config location:\n%s", out)
	}
}

// A site that declares the prefix itself must not get a duplicate location —
// but it must still get the error-log suppression, or declaring the path
// explicitly would silently opt out of the credential protection.
func TestNginxSelfDeclaredCredentialPrefixStillSuppressesErrorLog(t *testing.T) {
	out := renderSite(proxySite{
		Name:         "edge",
		Domains:      []string{"edge.example.com"},
		Upstream:     "127.0.0.1:8080",
		PathPrefixes: []string{"/ingest/"},
	})

	if got := strings.Count(out, "location /ingest/"); got != 1 || strings.Contains(out, "location ^~ /ingest/") {
		t.Errorf("expected exactly one /ingest/ location block, got %d:\n%s", got, out)
	}
	if !strings.Contains(out, "error_log /dev/null crit;") {
		t.Errorf("self-declared credential path lost error-log suppression:\n%s", out)
	}
}

func TestSiteServesPath(t *testing.T) {
	cases := []struct {
		name  string
		site  proxySite
		path  string
		serve bool
	}{
		{"no prefixes serves everything", proxySite{}, "/ingest/", true},
		{"root prefix serves everything", proxySite{PathPrefixes: []string{"/"}}, "/webrtc/", true},
		{"narrow prefix does not", proxySite{PathPrefixes: []string{"/graphql"}}, "/ingest/", false},
		{"matching prefix does", proxySite{PathPrefixes: []string{"/ingest/"}}, "/ingest/", true},
	}
	for _, tc := range cases {
		if got := siteServesPath(tc.site, tc.path); got != tc.serve {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.serve)
		}
	}
}

func bridgeFailoverMetadata() map[string]any {
	return map[string]any{"proxy_sites": []map[string]any{{
		"name":             "bridge",
		"domains":          []string{"bridge.example.com"},
		"upstream":         "127.0.0.1:18000",
		"profile":          "api",
		"backup_upstreams": []string{"10.89.0.3:18000", "10.89.0.1:18000", "127.0.0.1:18000"},
		"tls_mode":         "files",
		"tls_cert_path":    "/etc/frameworks/ingress/tls/bridge/tls.crt",
		"tls_key_path":     "/etc/frameworks/ingress/tls/bridge/tls.key",
	}}}
}

// Every location of a site with peer replicas (catch-all, which carries
// GraphQL, MCP and the subscription websocket, plus the decorated
// runtime-config and credential paths) must proxy through the upstream group,
// and only transport failures may move a request to a peer.
func TestRenderNginxConfigRoutesBridgeThroughLocalFirstUpstreamGroup(t *testing.T) {
	sites := normalizeProxySites(bridgeFailoverMetadata(), "docker")
	conf := renderNginxConfig(80, sites, nil)
	group := "upstream fw_upstream_0_bridge {\n" +
		"    server host.docker.internal:18000 max_fails=1 fail_timeout=10s;\n" +
		"    server 10.89.0.1:18000 backup max_fails=1 fail_timeout=10s;\n" +
		"    server 10.89.0.3:18000 backup max_fails=1 fail_timeout=10s;\n" +
		"}\n"
	if strings.Count(conf, group) != 1 {
		t.Fatalf("nginx config missing the local-first upstream group:\n%s", conf)
	}
	if strings.Contains(conf, "proxy_pass http://host.docker.internal:18000;") {
		t.Fatalf("a location still proxies only to the local replica:\n%s", conf)
	}
	passes := strings.Count(conf, "proxy_pass http://fw_upstream_0_bridge;")
	if passes == 0 || passes != strings.Count(conf, "proxy_next_upstream error timeout;") {
		t.Fatalf("every group location needs the transport-only retry policy (%d proxy_pass):\n%s", passes, conf)
	}
	for _, forbidden := range []string{"non_idempotent", "http_502", "http_503"} {
		if strings.Contains(conf, forbidden) {
			t.Fatalf("retry policy must not include %q:\n%s", forbidden, conf)
		}
	}
	for _, want := range []string{"location / {", "location = /runtime-config.js {", "location ^~ /ingest/ {", "proxy_set_header Upgrade $http_upgrade;"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("nginx config missing %q:\n%s", want, conf)
		}
	}
}

func TestRenderNginxConfigKeepsSingleUpstreamWithoutPeers(t *testing.T) {
	sites := normalizeProxySites(map[string]any{"proxy_sites": []map[string]any{{
		"domains": []string{"chartroom.example.com"}, "upstream": "127.0.0.1:18030",
	}}}, "native")
	conf := renderNginxConfig(80, sites, nil)
	if strings.Contains(conf, "upstream ") || strings.Contains(conf, "proxy_next_upstream") {
		t.Fatalf("site without peers gained an upstream group:\n%s", conf)
	}
	if !strings.Contains(conf, "proxy_pass http://127.0.0.1:18030;") {
		t.Fatalf("site without peers lost its direct proxy_pass:\n%s", conf)
	}
}

func TestRenderCaddyfileListsBridgePeersAfterLocalReplica(t *testing.T) {
	content := renderCaddyfile(normalizeProxySites(bridgeFailoverMetadata(), "native"))
	want := "    reverse_proxy 127.0.0.1:18000 10.89.0.1:18000 10.89.0.3:18000 {\n" +
		"        lb_policy first\n" +
		"        lb_retries 2\n" +
		"        fail_duration 10s\n" +
		"        max_fails 1\n" +
		"    }\n"
	if !strings.Contains(content, want) {
		t.Fatalf("Caddyfile missing local-first failover handler:\n%s", content)
	}
	if strings.Contains(content, "lb_retry_match") {
		t.Fatalf("Caddy must keep its default GET-only replay of sent requests:\n%s", content)
	}
}

func TestProxySiteMapsExposeUpstreamGroupForNativeTemplates(t *testing.T) {
	sites := proxySiteMapsForMode(bridgeFailoverMetadata(), "native")
	if len(sites) != 1 {
		t.Fatalf("sites len = %d, want 1", len(sites))
	}
	site := sites[0]
	if site["proxy_pass"] != "http://fw_upstream_0_bridge" || site["upstream_group"] != "fw_upstream_0_bridge" {
		t.Fatalf("proxy_pass/upstream_group = %v/%v", site["proxy_pass"], site["upstream_group"])
	}
	if site["upstream_server"] != "127.0.0.1:18000" {
		t.Fatalf("upstream_server = %v", site["upstream_server"])
	}
	if got := strings.Join(site["upstream_backups"].([]string), ","); got != "10.89.0.1:18000,10.89.0.3:18000" {
		t.Fatalf("upstream_backups = %v (primary must be deduplicated)", got)
	}
	nginx := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/nginx/templates/frameworks.conf.j2")
	if got := strings.Count(nginx, "        proxy_pass {{ site.proxy_pass }};\n{% if site.upstream_group | default('') | length > 0 %}\n        proxy_next_upstream error timeout;\n"); got != strings.Count(nginx, "proxy_pass {{ site.proxy_pass }};") {
		t.Fatalf("every native nginx site location must carry the failover policy (%d)", got)
	}
	for _, want := range []string{"upstream {{ site.upstream_group }} {", "server {{ site.upstream_server }} max_fails=1 fail_timeout=10s;", "server {{ backup }} backup max_fails=1 fail_timeout=10s;"} {
		if !strings.Contains(nginx, want) {
			t.Fatalf("native nginx template missing %q", want)
		}
	}
	caddy := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/caddy/templates/Caddyfile.j2")
	for _, want := range []string{"lb_policy first", "lb_retries {{ backups | length }}", "fail_duration 10s", "{{ upstreams | join(' ') }}"} {
		if !strings.Contains(caddy, want) {
			t.Fatalf("native Caddy template missing %q", want)
		}
	}
}

// Every Caddy configuration we render can use the internal CA ("tls internal"),
// and Caddy installs that CA's root into the host's system trust store unless
// told not to; each global block opts out.
func TestCaddyRenderPathsKeepInternalCAOutOfSystemTrust(t *testing.T) {
	surfaces := map[string]string{
		"reverse proxy renderer": renderCaddyfile([]proxySite{{Domains: []string{"bridge.example.com"}, Upstream: "127.0.0.1:18000", TLSMode: "internal"}}),
	}
	for _, path := range []string{
		"ansible/collections/ansible_collections/frameworks/infra/roles/caddy/templates/Caddyfile.j2",
		"ansible/collections/ansible_collections/frameworks/infra/roles/edge/templates/Caddyfile.native.j2",
		"edge/rootfs/etc/frameworks/templates/Caddyfile.bootstrap",
		"cli/internal/templates/edge/Caddyfile.tmpl",
	} {
		surfaces[path] = readRepoFile(t, path)
	}
	for name, content := range surfaces {
		global := content
		if end := strings.Index(content, "\n}\n"); end >= 0 {
			global = content[:end]
		}
		if !strings.Contains(global, "skip_install_trust") {
			t.Errorf("%s: global options do not set skip_install_trust:\n%s", name, global)
		}
	}
}
