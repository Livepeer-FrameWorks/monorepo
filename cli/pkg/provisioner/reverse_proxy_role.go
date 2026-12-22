package provisioner

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"frameworks/cli/internal/composelog"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
)

func NewReverseProxyProvisioner(serviceName string, defaultPort int, pool *ssh.Pool) (Provisioner, error) {
	root, err := FindAnsibleRoot()
	if err != nil {
		return nil, fmt.Errorf("%s: locate ansible root: %w", serviceName, err)
	}
	exec, err := ansiblerun.NewExecutor()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", serviceName, err)
	}
	return &RolePlaybookProvisioner{
		BaseProvisioner:  NewBaseProvisioner(serviceName, pool),
		RoleName:         "frameworks.infra.reverse_proxy:" + serviceName,
		PlaybookSelector: reverseProxyPlaybookSelector(serviceName),
		Builder:          reverseProxyVarsBuilder(serviceName, defaultPort),
		Detector:         serviceRoleDetect(serviceName),
		AnsibleRoot:      root,
		Executor:         exec,
		Ensurer: &ansiblerun.CollectionEnsurer{
			RequirementsFile: root + "/requirements.yml",
		},
	}, nil
}

func reverseProxyPlaybookSelector(serviceName string) func(ServiceConfig) string {
	return func(config ServiceConfig) string {
		switch config.Mode {
		case "docker":
			return "playbooks/compose_stack.yml"
		case "native":
			return "playbooks/" + serviceName + ".yml"
		default:
			return ""
		}
	}
}

func reverseProxyVarsBuilder(serviceName string, defaultPort int) RoleVarsBuilder {
	return func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error) {
		switch config.Mode {
		case "docker":
			return reverseProxyComposeVars(serviceName, defaultPort, host, config)
		case "native":
			switch serviceName {
			case "caddy":
				return caddyRoleVars(ctx, host, config, helpers)
			case "nginx":
				return nginxRoleVars(ctx, host, config, helpers)
			default:
				return nil, fmt.Errorf("%s: unsupported reverse proxy", serviceName)
			}
		default:
			return nil, fmt.Errorf("%s: unsupported mode %q (want docker|native)", serviceName, config.Mode)
		}
	}
}

func reverseProxyComposeVars(serviceName string, defaultPort int, host inventory.Host, config ServiceConfig) (map[string]any, error) {
	port := config.Port
	if port == 0 {
		port = defaultPort
	}
	image := config.Image
	if image == "" {
		switch serviceName {
		case "caddy", "nginx":
			var err error
			image, err = imageFromReleaseManifest(serviceName, config.Version, config.Metadata)
			if err != nil {
				return nil, fmt.Errorf("resolve %s image: %w", serviceName, err)
			}
		default:
			return nil, fmt.Errorf("%s: unsupported reverse proxy", serviceName)
		}
	}

	sites, err := routeMeshOnlySitesOverWireguard(serviceName, normalizeProxySites(config.Metadata, "docker"), host)
	if err != nil {
		return nil, err
	}
	var tap *tenantAliasPlayback
	if serviceName == "nginx" {
		tap = tenantAliasPlaybackFromMetadata(config.Metadata)
		if err := tap.routeOverWireguard(host); err != nil {
			return nil, err
		}
	}
	containerPort := 80
	httpsPort := metaInt(config.Metadata, "https_port")
	if httpsPort == 0 && (proxySitesNeedHTTPS(serviceName, sites) || tap != nil) {
		httpsPort = 443
	}
	certMounts := proxySiteVolumeMounts(sites)
	if tap != nil {
		// Privateer materializes per-tenant alias certs under this host dir;
		// bind-mounting the directory makes new tenant subdirs visible to the
		// containerized nginx without compose changes.
		certMounts = append(certMounts, ingress.TLSRoot+"/"+ingress.TenantAliasDirName)
	}
	configMounts, configFiles := reverseProxyContainerConfigs(serviceName, containerPort, sites, tap)
	compose := reverseProxyComposeContent(
		serviceName,
		image,
		port,
		containerPort,
		httpsPort,
		configMounts,
		certMounts,
	)
	vars := map[string]any{
		"compose_stack_name":            serviceName,
		"compose_stack_project_dir":     "/opt/frameworks/" + serviceName,
		"compose_stack_compose_content": compose,
		"compose_stack_files":           composeStackFiles(configFiles),
	}
	if tap != nil {
		vars["compose_stack_tenant_alias_ingress"] = map[string]any{
			"enabled": true, "tls_root": ingress.TLSRoot, "reader_group": ingress.ReaderGroup,
			"reload_trigger": ingress.ReloadTrigger, "applied_path": ingress.TenantAliasAppliedPath,
			"container_name": "frameworks-" + serviceName,
		}
	}
	return vars, nil
}

func reverseProxyContainerConfigs(serviceName string, port int, sites []proxySite, tap *tenantAliasPlayback) (map[string]string, map[string]any) {
	switch serviceName {
	case "caddy":
		return map[string]string{"Caddyfile": "/etc/caddy/Caddyfile"}, map[string]any{"Caddyfile": renderCaddyfile(sites)}
	default:
		mounts := map[string]string{
			"nginx.conf":      "/etc/nginx/nginx.conf",
			"frameworks.conf": "/etc/nginx/conf.d/frameworks.conf",
		}
		files := map[string]any{
			"nginx.conf":      renderNginxRootConfig("/etc/nginx/conf.d/frameworks.conf"),
			"frameworks.conf": renderNginxConfig(port, sites, tap),
		}
		if tap != nil {
			mounts["ingress-readers.sh"] = "/etc/nginx/ingress-readers.sh"
			files["ingress-readers.sh"] = nginxIngressReadersScript()
		}
		return mounts, files
	}
}

// Prepare the mounted certificate reader group before starting Nginx workers.
// Match the mounted directory's group without exposing keys to other users or
// granting the container access to Privateer's environment and mesh secrets.
func nginxIngressReadersScript() string {
	return `#!/bin/sh
set -eu
ingress_gid=$(stat -c '%g' /etc/frameworks/ingress/tls/tenant-alias)
ingress_group=$(awk -F: -v gid="$ingress_gid" '$3 == gid { print $1; exit }' /etc/group)
if [ -z "$ingress_group" ]; then
    ingress_group=frameworks-ingress
    if command -v groupadd >/dev/null 2>&1; then
        groupadd -g "$ingress_gid" "$ingress_group"
    else
        addgroup -g "$ingress_gid" -S "$ingress_group"
    fi
fi
if command -v usermod >/dev/null 2>&1; then
    usermod -a -G "$ingress_group" nginx
else
    addgroup nginx "$ingress_group"
fi
`
}

func reverseProxyComposeContent(
	serviceName, image string,
	hostPort, containerPort, httpsPort int,
	configMounts map[string]string,
	certMounts []string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, `services:
  %s:
    image: %s
    container_name: frameworks-%s
    restart: always
    ulimits:
      nofile:
        soft: 200000
        hard: 200000
    extra_hosts:
      - "host.docker.internal:host-gateway"
    ports:
      - "%d:%d"
`, serviceName, image, serviceName, hostPort, containerPort)

	if httpsPort > 0 {
		fmt.Fprintf(&b, "      - \"%d:443\"\n", httpsPort)
	}
	if serviceName == "nginx" {
		if _, aliases := configMounts["ingress-readers.sh"]; aliases {
			b.WriteString("    command: [\"/bin/sh\", \"-ec\", \". /etc/nginx/ingress-readers.sh; exec /docker-entrypoint.sh nginx -g 'daemon off;'\"]\n")
		}
	}
	b.WriteString(composelog.Block("    "))
	fmt.Fprintf(&b, `    volumes:
`)
	configNames := make([]string, 0, len(configMounts))
	for name := range configMounts {
		configNames = append(configNames, name)
	}
	sort.Strings(configNames)
	for _, name := range configNames {
		fmt.Fprintf(&b, "      - ./%s:%s:ro\n", name, configMounts[name])
	}
	for _, mount := range certMounts {
		fmt.Fprintf(&b, "      - %s:%s:ro\n", mount, mount)
	}
	if serviceName == "caddy" {
		b.WriteString("      - ./data:/data\n      - ./config:/config\n")
	}
	b.WriteString(`    networks:
      - frameworks
networks:
  frameworks:
    driver: bridge
`)
	return b.String()
}

func renderNginxRootConfig(includePath string) string {
	return fmt.Sprintf(`user nginx;
worker_processes auto;
worker_rlimit_nofile 200000;

events {
    worker_connections 16384;
    multi_accept on;
}

http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;

    server_tokens off;
    server_names_hash_bucket_size 128;
    # Full SNI hostnames need room for 253 bytes plus hash metadata.
    map_hash_bucket_size 512;
    types_hash_max_size 4096;
    types_hash_bucket_size 128;

    sendfile on;
    tcp_nopush on;
    tcp_nodelay on;

    keepalive_timeout 65s;
    keepalive_requests 10000;
    send_timeout 60s;

    # Publishing credentials travel in the path (/ingest/<streamKey> on Foghorn,
    # /webrtc/<streamKey> for WHIP, /<streamKey>.mkv for Matroska pushes). The
    # default combined format would write them to disk on every request, so the
    # logged URI and referrer are redacted instead. The host name follows the
    # combined fields.
%s    log_format frameworks_redacted '$remote_addr - $remote_user [$time_local] '
                                   '"$request_method $frameworks_logged_uri $server_protocol" '
                                   '$status $body_bytes_sent "$frameworks_logged_referer" "$http_user_agent" "$host"';
    access_log /var/log/nginx/access.log frameworks_redacted;

    include %s;
}
`, ingress.NginxCredentialMapBlocks("    "), includePath)
}

// caddyCredentialLogBlock redacts credential-bearing request URIs in Caddy's
// global logger. It must be global, not per-site: a site-level log directive
// covers access logs only, while upstream failures are emitted by the default
// logger and carry the full request URI.
var caddyCredentialLogBlock = `    log {
        format filter {
            wrap json
            fields {
                ` + ingress.CaddyCredentialURILogField() + `
            }
        }
    }
`

func renderCaddyfile(sites []proxySite) string {
	var b strings.Builder
	// skip_install_trust keeps the internal CA's root out of the host's system trust store.
	b.WriteString("{\n    admin localhost:2019\n    skip_install_trust\n")
	b.WriteString(caddyCredentialLogBlock)
	b.WriteString("}\n\n")
	if len(sites) == 0 {
		b.WriteString(":80 {\n    respond \"FrameWorks reverse proxy\" 200\n}\n")
		return b.String()
	}
	for _, site := range sites {
		if len(site.Domains) == 0 || site.Upstream == "" {
			continue
		}
		mainDomains, wwwHosts := splitWWWRedirectDomains(site.Domains)
		if site.TLSMode == "off" {
			// http-only site: no https target to canonicalize www onto.
			mainDomains, wwwHosts = site.Domains, nil
		}
		tlsDirective := caddyTLSDirective(site)
		for _, wwwHost := range wwwHosts {
			b.WriteString(wwwHost)
			b.WriteString(" {\n")
			if tlsDirective != "" {
				b.WriteString("    ")
				b.WriteString(tlsDirective)
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "    redir https://%s{uri} permanent\n", strings.TrimPrefix(wwwHost, "www."))
			b.WriteString("}\n\n")
		}
		b.WriteString(strings.Join(mainDomains, ", "))
		b.WriteString(" {\n")
		if tlsDirective != "" {
			b.WriteString("    ")
			b.WriteString(tlsDirective)
			b.WriteString("\n")
		}
		if site.TLSMode != "off" {
			b.WriteString("    header Strict-Transport-Security \"max-age=31536000\"\n")
		}
		writeCaddyRuntimeConfigHeaders(&b, site)
		writeCaddyProxyDirectives(&b, site)
		for _, directive := range site.ExtraDirectives {
			b.WriteString("    ")
			b.WriteString(directive)
			b.WriteString("\n")
		}
		b.WriteString("}\n\n")
	}
	return b.String()
}

// writeCaddyRuntimeConfigHeaders makes browser-visible deployment config
// immediately replaceable during provider changes and key rotation. It only
// decorates sites that already serve the path, so it cannot widen routing.
func writeCaddyRuntimeConfigHeaders(b *strings.Builder, site proxySite) {
	const path = "/runtime-config.js"
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") || !siteServesPath(site, path) {
		return
	}
	b.WriteString("    @runtime_config path /runtime-config.js\n")
	b.WriteString("    header @runtime_config {\n")
	b.WriteString("        Cache-Control \"no-store\"\n")
	b.WriteString("        -Expires\n")
	b.WriteString("    }\n")
}

// splitWWWRedirectDomains partitions a site's domain list into served domains
// and www.X aliases whose apex X is also in the list; the aliases get
// canonicalizing 301s instead of duplicate content.
func splitWWWRedirectDomains(domains []string) (main []string, wwwHosts []string) {
	set := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		set[domain] = struct{}{}
	}
	for _, domain := range domains {
		if strings.HasPrefix(domain, "www.") {
			if _, ok := set[strings.TrimPrefix(domain, "www.")]; ok {
				wwwHosts = append(wwwHosts, domain)
				continue
			}
		}
		main = append(main, domain)
	}
	return main, wwwHosts
}

func renderNginxConfig(port int, sites []proxySite, tap *tenantAliasPlayback) string {
	var b strings.Builder
	switch {
	case tap != nil || nginxSitesServeTLS(sites):
		writeNginxDefaultServers(&b, port)
	case len(sites) == 0:
		fmt.Fprintf(&b, "server {\n    listen %d default_server;\n    server_name _;\n    return 404;\n}\n", port)
	}
	for _, site := range sites {
		writeNginxUpstreamGroup(&b, site)
	}
	for _, site := range sites {
		if len(site.Domains) == 0 || site.Upstream == "" {
			continue
		}
		if site.TLSMode != "files" || site.TLSCertPath == "" || site.TLSKeyPath == "" {
			// HTTP-only site: nothing to redirect to.
			writeNginxServer(&b, port, "", site)
			continue
		}
		mainDomains, wwwHosts := splitWWWRedirectDomains(site.Domains)
		writeNginxHTTPSRedirectServer(&b, port, mainDomains)
		for _, wwwHost := range wwwHosts {
			writeNginxWWWRedirectServers(&b, port, wwwHost, site)
		}
		mainSite := site
		mainSite.Domains = mainDomains
		writeNginxServer(&b, 443, " ssl", mainSite)
	}
	if tap != nil {
		writeNginxTenantAliasPlayback(&b, tap)
	}
	return b.String()
}

func nginxSitesServeTLS(sites []proxySite) bool {
	for _, site := range sites {
		if len(site.Domains) > 0 && site.Upstream != "" && site.TLSMode == "files" && site.TLSCertPath != "" && site.TLSKeyPath != "" {
			return true
		}
	}
	return false
}

// writeNginxDefaultServers renders the default servers of the public
// listeners. nginx sends a request or handshake whose Host or SNI matches no
// server_name to the default server of its listen socket, which is the first
// server in the file unless one is marked default_server; the tenant-alias
// catch-all has an empty certificate path for every name outside its map.
// Load-balancer monitors probe the origin IP, so /health answers on the plain
// default as on every site's plain server. A TLS handshake for an unknown or
// missing SNI is refused with an unrecognized_name alert before any
// certificate is loaded.
func writeNginxDefaultServers(b *strings.Builder, port int) {
	fmt.Fprintf(b, "server {\n    listen %d default_server;\n    server_name _;\n\n    location = /health {\n        return 204;\n    }\n\n    location / {\n        return 404;\n    }\n}\n\n", port)
	b.WriteString("server {\n    listen 443 ssl default_server;\n    server_name _;\n    ssl_reject_handshake on;\n}\n\n")
}

// tenantAliasPlayback configures the SNI catch-all that serves
// foghorn.<tenant>.<zone>.<root> playback hosts on Foghorn-fronting nginx.
// Mirrors the Ansible role's nginx_tenant_alias_playback (native mode); this
// Go renderer is the docker-mode parity path.
type tenantAliasPlayback struct {
	ServiceLabel string
	ZoneLabel    string
	RootDomain   string
	UpstreamPort int
	// MeshOnly marks a local Foghorn that answers only on loopback and the
	// host's WireGuard address (LocalUpstreamOnLoopbackAndMesh).
	MeshOnly bool
	// Upstream is where docker-mode nginx reaches the local Foghorn; empty
	// means the Docker gateway alias at UpstreamPort.
	Upstream string
}

// routeOverWireguard points a mesh-only Foghorn's tenant-alias upstream at the
// host's WireGuard address, as routeMeshOnlySitesOverWireguard does for sites.
func (tap *tenantAliasPlayback) routeOverWireguard(host inventory.Host) error {
	if tap == nil || !tap.MeshOnly {
		return nil
	}
	wireguardIP := strings.TrimSpace(host.WireguardIP)
	if wireguardIP == "" {
		return fmt.Errorf("nginx: tenant-alias playback fronts a Foghorn that listens only on loopback and the WireGuard address, and a docker-mode nginx cannot reach host loopback; host %s needs a wireguard_ip, or run nginx in native mode", host.Name)
	}
	tap.Upstream = net.JoinHostPort(wireguardIP, strconv.Itoa(tap.UpstreamPort))
	return nil
}

func tenantAliasPlaybackFromMetadata(metadata map[string]any) *tenantAliasPlayback {
	raw, ok := metadata["tenant_alias_playback"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	tap := &tenantAliasPlayback{
		ServiceLabel: stringValue(raw["service_label"]),
		ZoneLabel:    stringValue(raw["zone_label"]),
		RootDomain:   stringValue(raw["root_domain"]),
		UpstreamPort: metaInt(raw, "upstream_port"),
		MeshOnly:     boolValue(raw["mesh_only"]).value,
	}
	if tap.RootDomain == "" {
		return nil
	}
	if tap.ServiceLabel == "" {
		tap.ServiceLabel = "foghorn"
	}
	if tap.ZoneLabel == "" {
		tap.ZoneLabel = "cdn"
	}
	if tap.UpstreamPort == 0 {
		tap.UpstreamPort = 18008
	}
	return tap
}

// writeNginxTenantAliasPlayback renders the tenant-alias catch-all: a map
// deriving the alias subdomain from SNI, an :80 redirect server, and a :443
// server whose cert paths are resolved per-handshake from Privateer's
// tenant-alias directory. One static block serves every alias tenant; a
// tenant whose cert is not yet on disk fails only its own TLS handshake
// (variable cert paths are not validated by `nginx -t`).
func writeNginxTenantAliasPlayback(b *strings.Builder, tap *tenantAliasPlayback) {
	rootRe := strings.ReplaceAll(tap.RootDomain, ".", `\.`)
	hostRe := fmt.Sprintf(`%s\.[a-z0-9][a-z0-9-]*\.%s\.%s`, tap.ServiceLabel, tap.ZoneLabel, rootRe)
	aliasCertDir := ingress.TLSRoot + "/" + ingress.TenantAliasDirName
	fmt.Fprintf(b, "map $ssl_server_name $fw_tenant_alias_bundle {\n    default \"\";\n    include %s/%s;\n}\n\n", aliasCertDir, ingress.TenantAliasMapName)
	fmt.Fprintf(b, "server {\n    listen 80;\n    server_name ~^%s$;\n\n    location / {\n        return 308 https://$host$request_uri;\n    }\n}\n\n", hostRe)
	fmt.Fprintf(b, "server {\n    listen 443 ssl;\n    server_name ~^%s$;\n    http2 on;\n    ssl_certificate %s/$fw_tenant_alias_bundle/tls.crt;\n    ssl_certificate_key %s/$fw_tenant_alias_bundle/tls.key;\n",
		hostRe, aliasCertDir, aliasCertDir)
	// Docker-mode nginx reaches a host-native foghorn via the compose
	// extra_hosts gateway alias, matching normalizeProxyUpstream's rewrite.
	upstream := tap.Upstream
	if upstream == "" {
		upstream = fmt.Sprintf("host.docker.internal:%d", tap.UpstreamPort)
	}
	aliasSite := proxySite{Upstream: upstream, Profile: "media_delivery"}
	writeNginxPrivatePathLocations(b, aliasSite)
	writeNginxCredentialPathLocation(b, aliasSite)
	b.WriteString("\n    location / {\n")
	writeNginxProxyBlock(b, aliasSite)
	b.WriteString("    }\n}\n\n")
}

func writeCaddyProxyDirectives(b *strings.Builder, site proxySite) {
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
		b.WriteString("    @media_ingest_health {\n")
		b.WriteString("        path /healthz\n")
		b.WriteString("        method GET HEAD\n")
		b.WriteString("    }\n")
		fmt.Fprintf(b, "    reverse_proxy @media_ingest_health %s\n", site.Upstream)
		b.WriteString("    @media_ingest {\n")
		b.WriteString("        path /live /live/*\n")
		b.WriteString("        method POST PUT\n")
		b.WriteString("    }\n")
		fmt.Fprintf(b, "    reverse_proxy @media_ingest %s {\n", site.Upstream)
		if caddyHTTPSUpstreamNeedsHostRewrite(site.Upstream) {
			b.WriteString("        header_up Host {upstream_hostport}\n")
		}
		b.WriteString("        header_up X-Real-IP {remote_host}\n")
		b.WriteString("        header_up X-Forwarded-For {remote_host}\n")
		b.WriteString("    }\n")
		b.WriteString("    respond 404\n")
		return
	}
	fmt.Fprintf(b, "    @private path %s\n    respond @private 404\n", strings.Join(ingress.PrivatePaths(), " "))
	paths := site.PathPrefixes
	if len(paths) == 0 {
		writeCaddyReverseProxy(b, "", site)
		return
	}
	// respond runs before reverse_proxy, so the matcher must leave out the
	// forwarded paths. An unmatched path would get an empty 200.
	fmt.Fprintf(b, "    @unrouted not path %s\n    respond @unrouted 404\n", strings.Join(paths, " "))
	for _, path := range paths {
		writeCaddyReverseProxy(b, path, site)
	}
}

func writeCaddyReverseProxy(b *strings.Builder, matcher string, site proxySite) {
	b.WriteString("    reverse_proxy ")
	if matcher != "" {
		b.WriteString(matcher)
		b.WriteString(" ")
	}
	b.WriteString(strings.Join(caddyUpstreams(site), " "))
	hostRewrite := caddyHTTPSUpstreamNeedsHostRewrite(site.Upstream)
	if !hostRewrite && len(site.BackupUpstreams) == 0 {
		b.WriteString("\n")
		return
	}
	b.WriteString(" {\n")
	if len(site.BackupUpstreams) > 0 {
		// Local replica first; peers only while it is failing. Caddy retries a
		// request on another upstream only when the dial failed, or for GETs
		// when the round-trip failed, so a POST that reached a replica is never
		// replayed. Application 5xx responses do not mark a replica down.
		b.WriteString("        lb_policy first\n")
		fmt.Fprintf(b, "        lb_retries %d\n", len(site.BackupUpstreams))
		b.WriteString("        fail_duration 10s\n")
		b.WriteString("        max_fails 1\n")
	}
	if hostRewrite {
		b.WriteString("        header_up Host {upstream_hostport}\n")
	}
	b.WriteString("    }\n")
}

// caddyUpstreams lists the site's primary upstream followed by its backups,
// all carrying the primary's scheme (Caddy requires one scheme per handler).
func caddyUpstreams(site proxySite) []string {
	scheme, _ := splitUpstreamScheme(site.Upstream)
	out := []string{site.Upstream}
	for _, backup := range site.BackupUpstreams {
		out = append(out, scheme+backup)
	}
	return out
}

func caddyHTTPSUpstreamNeedsHostRewrite(upstream string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(upstream)), "https://")
}

// writeNginxHTTPSRedirectServer renders the plain-HTTP side of a TLS site:
// /health answers LB health probes on :80 (Navigator monitors expect 2xx),
// every real path redirects to HTTPS.
func writeNginxHTTPSRedirectServer(b *strings.Builder, port int, domains []string) {
	fmt.Fprintf(b, "server {\n    listen %d;\n    server_name %s;\n\n    location = /health {\n        return 204;\n    }\n\n    location / {\n        return 308 https://$host$request_uri;\n    }\n}\n\n", port, strings.Join(domains, " "))
}

// writeNginxWWWRedirectServers renders the canonicalizing www.X -> X 301 on
// both the plain and TLS listeners (the site cert's SANs cover both names).
func writeNginxWWWRedirectServers(b *strings.Builder, port int, wwwHost string, site proxySite) {
	apex := strings.TrimPrefix(wwwHost, "www.")
	fmt.Fprintf(b, "server {\n    listen %d;\n    server_name %s;\n\n    location / {\n        return 301 https://%s$request_uri;\n    }\n}\n\n", port, wwwHost, apex)
	fmt.Fprintf(b, "server {\n    listen 443 ssl;\n    server_name %s;\n    http2 on;\n    ssl_certificate %s;\n    ssl_certificate_key %s;\n    add_header Strict-Transport-Security \"max-age=31536000\" always;\n\n    location / {\n        return 301 https://%s$request_uri;\n    }\n}\n\n", wwwHost, site.TLSCertPath, site.TLSKeyPath, apex)
}

func writeNginxServer(b *strings.Builder, port int, listenSuffix string, site proxySite) {
	fmt.Fprintf(b, "server {\n    listen %d%s;\n    server_name %s;\n", port, listenSuffix, strings.Join(site.Domains, " "))
	if listenSuffix != "" {
		fmt.Fprintf(b, "    http2 on;\n    ssl_certificate %s;\n    ssl_certificate_key %s;\n", site.TLSCertPath, site.TLSKeyPath)
		b.WriteString("    add_header Strict-Transport-Security \"max-age=31536000\" always;\n")
	}
	paths := site.PathPrefixes
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
		b.WriteString("\n    location = /healthz {\n")
		b.WriteString("        limit_except GET HEAD { deny all; }\n")
		writeNginxProxyBlock(b, site)
		b.WriteString("    }\n")
		paths = []string{"^~ /live/"}
	}
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	writeNginxPrivatePathLocations(b, site)
	writeNginxRuntimeConfigLocation(b, site)
	writeNginxCredentialPathLocation(b, site)
	for _, path := range paths {
		fmt.Fprintf(b, "\n    location %s {\n", path)
		if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
			b.WriteString("        limit_except POST PUT { deny all; }\n")
		}
		// A site that declares a credential-bearing prefix itself gets the
		// error-log suppression on its own location rather than a second one.
		if isCredentialPath(path) {
			b.WriteString("        error_log /dev/null crit;\n")
		}
		writeNginxProxyBlock(b, site)
		b.WriteString("    }\n")
	}
	// Without a matching location nginx serves its built-in document root.
	if !slices.Contains(paths, "/") && !strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
		b.WriteString("\n    location / {\n        return 404;\n    }\n")
	}
	b.WriteString("}\n\n")
}

// writeNginxPrivatePathLocations refuses the private paths of the service
// behind a site. nginx compares an exact location with the decoded path after
// merging slashes, so other spellings of the path are refused as well. A
// media_ingest site forwards an allowlist that contains none of them.
func writeNginxPrivatePathLocations(b *strings.Builder, site proxySite) {
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
		return
	}
	for _, path := range ingress.PrivatePaths() {
		fmt.Fprintf(b, "\n    location = %s {\n        return 404;\n    }\n", path)
	}
}

// writeNginxRuntimeConfigLocation makes the browser-visible deployment config
// immediately replaceable during provider changes and key rotation. It only
// decorates sites that already serve the path, so it cannot widen routing.
func writeNginxRuntimeConfigLocation(b *strings.Builder, site proxySite) {
	const path = "/runtime-config.js"
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") || !siteServesPath(site, path) {
		return
	}
	fmt.Fprintf(b, "\n    location = %s {\n", path)
	b.WriteString("        proxy_hide_header Cache-Control;\n")
	b.WriteString("        proxy_hide_header Expires;\n")
	b.WriteString("        add_header Cache-Control \"no-store\" always;\n")
	writeNginxProxyBlock(b, site)
	b.WriteString("    }\n")
}

// credentialPathPrefixes are request paths whose first segment is a publishing
// credential rather than an identifier.
var credentialPathPrefixes = ingress.CredentialPathPrefixes()

// writeNginxCredentialPathLocation carves the credential-bearing paths a site
// already serves out into their own locations so their error logging can be
// suppressed.
//
// The access log is redacted by log_format, but nginx's error log has no
// configurable format and includes the full request line ("POST /ingest/<key>")
// on upstream failures — a timeout or refused connection would write the
// publisher's credential to disk. This location discards its error log because
// severity filtering cannot guarantee that a request-bearing critical entry
// will never be emitted; startup and configuration errors still use the global
// log.
//
// Only paths the site would already route are decorated: a log policy must not
// widen a site's routing surface, and a site restricted to (say) /graphql must
// not start proxying /ingest/ to its upstream.
func writeNginxCredentialPathLocation(b *strings.Builder, site proxySite) {
	for _, prefix := range credentialPathPrefixes {
		if !siteServesPath(site, prefix) || siteDeclaresPath(site, prefix) {
			continue
		}
		fmt.Fprintf(b, "\n    location ^~ %s {\n", prefix)
		b.WriteString("        error_log /dev/null crit;\n")
		writeNginxProxyBlock(b, site)
		b.WriteString("    }\n")
		// nginx matches the prefix above against the decoded path with merged
		// slashes, but case-sensitively. No upstream routes another case, and a
		// refusal here writes no upstream failure to the error log.
		fmt.Fprintf(b, "\n    location ~* ^%s {\n        return 404;\n    }\n", prefix)
	}
}

// siteServesPath reports whether the site's configured prefixes already route
// the given path. A site with no explicit prefixes serves "/" and so serves
// everything.
func siteServesPath(site proxySite, path string) bool {
	if len(site.PathPrefixes) == 0 {
		return true
	}
	for _, prefix := range site.PathPrefixes {
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// siteDeclaresPath reports whether the site already renders its own location
// for exactly this prefix, which would collide with the decorated one.
func siteDeclaresPath(site proxySite, path string) bool {
	for _, prefix := range site.PathPrefixes {
		if strings.TrimSuffix(prefix, "/") == strings.TrimSuffix(path, "/") {
			return true
		}
	}
	return false
}

// isCredentialPath reports whether a site-declared prefix is one of the
// credential-bearing paths.
func isCredentialPath(path string) bool {
	for _, prefix := range credentialPathPrefixes {
		if strings.TrimSuffix(prefix, "/") == strings.TrimSuffix(path, "/") {
			return true
		}
	}
	return false
}

// nginxUpstreamFailTimeout is how long nginx keeps a replica out of rotation
// after a failed connection before probing it again with live traffic.
const nginxUpstreamFailTimeout = "10s"

// writeNginxUpstreamGroup renders the upstream block for a site that has peer
// replicas: the local upstream serves all traffic while it accepts connections,
// and the backups take over only while it is marked failed.
func writeNginxUpstreamGroup(b *strings.Builder, site proxySite) {
	if site.UpstreamGroup == "" {
		return
	}
	_, primary := splitUpstreamScheme(site.Upstream)
	fmt.Fprintf(b, "upstream %s {\n", site.UpstreamGroup)
	fmt.Fprintf(b, "    server %s max_fails=1 fail_timeout=%s;\n", primary, nginxUpstreamFailTimeout)
	for _, backup := range site.BackupUpstreams {
		fmt.Fprintf(b, "    server %s backup max_fails=1 fail_timeout=%s;\n", backup, nginxUpstreamFailTimeout)
	}
	b.WriteString("}\n\n")
}

// nginxSiteProxyPass is the proxy_pass target: the site's upstream group when
// it has peer replicas, otherwise its single upstream.
func nginxSiteProxyPass(site proxySite) string {
	if site.UpstreamGroup == "" {
		return nginxProxyPassTarget(site.Upstream)
	}
	scheme, _ := splitUpstreamScheme(site.Upstream)
	if scheme == "" {
		scheme = "http://"
	}
	return scheme + site.UpstreamGroup
}

func writeNginxProxyBlock(b *strings.Builder, site proxySite) {
	profile := nginxProxyProfile(site.Profile)
	forwardedFor := "$proxy_add_x_forwarded_for"
	if strings.EqualFold(strings.TrimSpace(site.Profile), "media_ingest") {
		forwardedFor = "$remote_addr"
	}
	fmt.Fprintf(b, `        proxy_pass %s;
        proxy_http_version 1.1;
        client_max_body_size %s;
        client_body_timeout %s;
        send_timeout %s;
        proxy_request_buffering %s;
        proxy_buffering %s;
        proxy_buffer_size %s;
        proxy_buffers %s;
        proxy_busy_buffers_size %s;
        proxy_connect_timeout %s;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For %s;
        proxy_set_header X-Forwarded-Proto $scheme;
`,
		nginxSiteProxyPass(site),
		firstNonEmpty(site.ClientMaxBodySize, profile.ClientMaxBodySize),
		firstNonEmpty(site.ClientBodyTimeout, profile.ClientBodyTimeout),
		firstNonEmpty(site.SendTimeout, profile.SendTimeout),
		onOff(site.ProxyRequestBuffering.Or(profile.ProxyRequestBuffering)),
		onOff(site.ProxyBuffering.Or(profile.ProxyBuffering)),
		firstNonEmpty(site.ProxyBufferSize, profile.ProxyBufferSize),
		firstNonEmpty(site.ProxyBuffers, profile.ProxyBuffers),
		firstNonEmpty(site.ProxyBusyBuffersSize, profile.ProxyBusyBuffersSize),
		firstNonEmpty(site.ProxyConnectTimeout, profile.ProxyConnectTimeout),
		forwardedFor,
	)
	if site.UpstreamGroup != "" {
		// Only transport failures move a request to the next replica. nginx never
		// passes a POST/PATCH/LOCK on once it reached a replica (no
		// non_idempotent), so a GraphQL mutation is retried only when the local
		// connection was refused. Application 502/503 answers are not failures.
		b.WriteString(`        proxy_next_upstream error timeout;
        proxy_next_upstream_timeout 15s;
`)
	}
	if site.Websocket.Or(profile.Websocket) {
		b.WriteString(`        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
`)
	}
	fmt.Fprintf(b, `        proxy_read_timeout %s;
        proxy_send_timeout %s;
`,
		firstNonEmpty(site.ProxyReadTimeout, profile.ProxyReadTimeout),
		firstNonEmpty(site.ProxySendTimeout, profile.ProxySendTimeout),
	)
}

type optionalBool struct {
	set   bool
	value bool
}

func boolValue(v any) optionalBool {
	switch typed := v.(type) {
	case bool:
		return optionalBool{set: true, value: typed}
	case string:
		if typed == "" {
			return optionalBool{}
		}
		return optionalBool{set: true, value: truthyString(typed)}
	default:
		return optionalBool{}
	}
}

func (b optionalBool) Or(fallback bool) bool {
	if b.set {
		return b.value
	}
	return fallback
}

type nginxProxyProfileConfig struct {
	ClientMaxBodySize     string
	ClientBodyTimeout     string
	SendTimeout           string
	ProxyRequestBuffering bool
	ProxyBuffering        bool
	ProxyBufferSize       string
	ProxyBuffers          string
	ProxyBusyBuffersSize  string
	ProxyConnectTimeout   string
	ProxyReadTimeout      string
	ProxySendTimeout      string
	Websocket             bool
}

func nginxProxyProfile(profile string) nginxProxyProfileConfig {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "web_ui":
		return nginxProxyProfileConfig{
			ClientMaxBodySize:     "16m",
			ClientBodyTimeout:     "60s",
			SendTimeout:           "60s",
			ProxyRequestBuffering: true,
			ProxyBuffering:        true,
			ProxyBufferSize:       "32k",
			ProxyBuffers:          "8 32k",
			ProxyBusyBuffersSize:  "64k",
			ProxyConnectTimeout:   "5s",
			ProxyReadTimeout:      "300s",
			ProxySendTimeout:      "300s",
			Websocket:             true,
		}
	case "media_ingest":
		return nginxProxyProfileConfig{
			ClientMaxBodySize:     "512m",
			ClientBodyTimeout:     "900s",
			SendTimeout:           "900s",
			ProxyRequestBuffering: false,
			ProxyBuffering:        false,
			ProxyBufferSize:       "32k",
			ProxyBuffers:          "8 32k",
			ProxyBusyBuffersSize:  "64k",
			ProxyConnectTimeout:   "5s",
			ProxyReadTimeout:      "900s",
			ProxySendTimeout:      "900s",
			Websocket:             false,
		}
	case "media_delivery":
		return nginxProxyProfileConfig{
			ClientMaxBodySize:     "16m",
			ClientBodyTimeout:     "300s",
			SendTimeout:           "300s",
			ProxyRequestBuffering: false,
			ProxyBuffering:        true,
			ProxyBufferSize:       "32k",
			ProxyBuffers:          "8 32k",
			ProxyBusyBuffersSize:  "64k",
			ProxyConnectTimeout:   "5s",
			ProxyReadTimeout:      "300s",
			ProxySendTimeout:      "300s",
			Websocket:             false,
		}
	default:
		return nginxProxyProfileConfig{
			ClientMaxBodySize:     "16m",
			ClientBodyTimeout:     "60s",
			SendTimeout:           "60s",
			ProxyRequestBuffering: true,
			ProxyBuffering:        true,
			ProxyBufferSize:       "32k",
			ProxyBuffers:          "8 32k",
			ProxyBusyBuffersSize:  "64k",
			ProxyConnectTimeout:   "5s",
			ProxyReadTimeout:      "300s",
			ProxySendTimeout:      "300s",
			Websocket:             true,
		}
	}
}

func onOff(value bool) string {
	if value {
		return "on"
	}
	return "off"
}

func truthyString(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func metaIntOrDefault(metadata map[string]any, key string, fallback int) int {
	value := metaInt(metadata, key)
	if value == 0 {
		return fallback
	}
	return value
}

func caddyTLSDirective(site proxySite) string {
	switch site.TLSMode {
	case "", "auto":
		return ""
	case "off":
		return "tls off"
	case "internal":
		return "tls internal"
	case "files":
		if site.TLSCertPath != "" && site.TLSKeyPath != "" {
			return "tls " + site.TLSCertPath + " " + site.TLSKeyPath
		}
	}
	return ""
}

type proxySite struct {
	Name     string
	Domains  []string
	Upstream string
	// MeshOnly marks a local upstream that listens only on loopback and the
	// host's WireGuard address (LocalUpstreamOnLoopbackAndMesh).
	MeshOnly              bool
	Profile               string
	PathPrefixes          []string
	TLSBundleID           string
	TLSMode               string
	TLSCertPath           string
	TLSKeyPath            string
	ClientMaxBodySize     string
	ClientBodyTimeout     string
	SendTimeout           string
	ProxyRequestBuffering optionalBool
	ProxyBuffering        optionalBool
	ProxyBufferSize       string
	ProxyBuffers          string
	ProxyBusyBuffersSize  string
	ProxyConnectTimeout   string
	ProxyReadTimeout      string
	ProxySendTimeout      string
	Websocket             optionalBool
	ExtraDirectives       []string
	// BackupUpstreams are scheme-less host:port peers of Upstream (the other
	// replicas of the same service in the cell), used only while Upstream fails.
	BackupUpstreams []string
	// UpstreamGroup names the nginx upstream block rendered for a site with
	// BackupUpstreams; empty otherwise.
	UpstreamGroup string
}

func proxySiteMapsForMode(metadata map[string]any, mode string) []map[string]any {
	sites := normalizeProxySites(metadata, mode)
	out := make([]map[string]any, 0, len(sites))
	for _, site := range sites {
		item := map[string]any{
			"domains":    site.Domains,
			"upstream":   site.Upstream,
			"proxy_pass": nginxSiteProxyPass(site),
		}
		if site.UpstreamGroup != "" {
			_, primary := splitUpstreamScheme(site.Upstream)
			item["upstream_group"] = site.UpstreamGroup
			item["upstream_server"] = primary
			item["upstream_backups"] = site.BackupUpstreams
		}
		if site.Profile != "" {
			item["profile"] = site.Profile
		}
		if site.Name != "" {
			item["name"] = site.Name
		}
		if len(site.PathPrefixes) > 0 {
			item["path_prefixes"] = site.PathPrefixes
		}
		if site.TLSBundleID != "" {
			item["tls_bundle_id"] = site.TLSBundleID
		}
		if site.TLSMode != "" {
			item["tls_mode"] = site.TLSMode
		}
		if site.TLSCertPath != "" {
			item["tls_cert_path"] = site.TLSCertPath
		}
		if site.TLSKeyPath != "" {
			item["tls_key_path"] = site.TLSKeyPath
		}
		if site.ClientMaxBodySize != "" {
			item["client_max_body_size"] = site.ClientMaxBodySize
		}
		if site.ClientBodyTimeout != "" {
			item["client_body_timeout"] = site.ClientBodyTimeout
		}
		if site.SendTimeout != "" {
			item["send_timeout"] = site.SendTimeout
		}
		if site.ProxyRequestBuffering.set {
			item["proxy_request_buffering"] = site.ProxyRequestBuffering.value
		}
		if site.ProxyBuffering.set {
			item["proxy_buffering"] = site.ProxyBuffering.value
		}
		if site.ProxyBufferSize != "" {
			item["proxy_buffer_size"] = site.ProxyBufferSize
		}
		if site.ProxyBuffers != "" {
			item["proxy_buffers"] = site.ProxyBuffers
		}
		if site.ProxyBusyBuffersSize != "" {
			item["proxy_busy_buffers_size"] = site.ProxyBusyBuffersSize
		}
		if site.ProxyConnectTimeout != "" {
			item["proxy_connect_timeout"] = site.ProxyConnectTimeout
		}
		if site.ProxyReadTimeout != "" {
			item["proxy_read_timeout"] = site.ProxyReadTimeout
		}
		if site.ProxySendTimeout != "" {
			item["proxy_send_timeout"] = site.ProxySendTimeout
		}
		if site.Websocket.set {
			item["websocket"] = site.Websocket.value
		}
		if len(site.ExtraDirectives) > 0 {
			item["extra_directives"] = site.ExtraDirectives
		}
		out = append(out, item)
	}
	return out
}

func normalizeProxySites(metadata map[string]any, mode string) []proxySite {
	rawSites := rawProxySitesFromMetadata(metadata)
	sites := make([]proxySite, 0, len(rawSites))
	for _, raw := range rawSites {
		site := proxySite{
			Name:                  stringValue(raw["name"]),
			Domains:               stringSliceValue(raw["domains"]),
			Upstream:              normalizeProxyUpstream(stringValue(raw["upstream"]), mode),
			MeshOnly:              boolValue(raw["mesh_only"]).value,
			Profile:               stringValue(raw["profile"]),
			PathPrefixes:          normalizePathPrefixes(raw),
			TLSBundleID:           stringValue(raw["tls_bundle_id"]),
			TLSMode:               strings.ToLower(stringValue(raw["tls_mode"])),
			TLSCertPath:           stringValue(raw["tls_cert_path"]),
			TLSKeyPath:            stringValue(raw["tls_key_path"]),
			ClientMaxBodySize:     stringValue(raw["client_max_body_size"]),
			ClientBodyTimeout:     stringValue(raw["client_body_timeout"]),
			SendTimeout:           stringValue(raw["send_timeout"]),
			ProxyRequestBuffering: boolValue(raw["proxy_request_buffering"]),
			ProxyBuffering:        boolValue(raw["proxy_buffering"]),
			ProxyBufferSize:       stringValue(raw["proxy_buffer_size"]),
			ProxyBuffers:          stringValue(raw["proxy_buffers"]),
			ProxyBusyBuffersSize:  stringValue(raw["proxy_busy_buffers_size"]),
			ProxyConnectTimeout:   stringValue(raw["proxy_connect_timeout"]),
			ProxyReadTimeout:      stringValue(raw["proxy_read_timeout"]),
			ProxySendTimeout:      stringValue(raw["proxy_send_timeout"]),
			Websocket:             boolValue(raw["websocket"]),
			ExtraDirectives:       stringSliceValue(raw["extra_directives"]),
		}
		if site.TLSMode == "" && site.TLSCertPath != "" && site.TLSKeyPath != "" {
			site.TLSMode = "files"
		}
		if len(site.Domains) == 0 || site.Upstream == "" {
			continue
		}
		site.BackupUpstreams = normalizeBackupUpstreams(raw["backup_upstreams"], site.Upstream, mode)
		if len(site.BackupUpstreams) > 0 {
			site.UpstreamGroup = nginxUpstreamGroupName(len(sites), site.Name)
		}
		sites = append(sites, site)
	}
	return sites
}

// normalizeBackupUpstreams returns the scheme-less host:port backups for a
// site, dropping any that duplicate the primary.
func normalizeBackupUpstreams(raw any, primary, mode string) []string {
	_, primaryHostPort := splitUpstreamScheme(primary)
	var out []string
	seen := map[string]struct{}{primaryHostPort: {}}
	for _, backup := range stringSliceValue(raw) {
		_, hostPort := splitUpstreamScheme(normalizeProxyUpstream(backup, mode))
		if _, dup := seen[hostPort]; dup || hostPort == "" {
			continue
		}
		seen[hostPort] = struct{}{}
		out = append(out, hostPort)
	}
	return out
}

// nginxUpstreamGroupName derives a unique nginx upstream identifier for the
// site at index in the rendered site list.
func nginxUpstreamGroupName(index int, name string) string {
	slug := strings.Trim(nginxUpstreamNameInvalid.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if slug == "" {
		return fmt.Sprintf("fw_upstream_%d", index)
	}
	return fmt.Sprintf("fw_upstream_%d_%s", index, slug)
}

var nginxUpstreamNameInvalid = regexp.MustCompile(`[^a-z0-9]+`)

func splitUpstreamScheme(upstream string) (scheme, hostPort string) {
	upstream = strings.TrimSpace(upstream)
	for _, candidate := range []string{"http://", "https://"} {
		if strings.HasPrefix(strings.ToLower(upstream), candidate) {
			return upstream[:len(candidate)], upstream[len(candidate):]
		}
	}
	return "", upstream
}

func rawProxySitesFromMetadata(metadata map[string]any) []map[string]any {
	if sites, ok := metadata["proxy_sites"].([]map[string]any); ok {
		return sites
	}
	if sites, ok := metadata["sites"].([]map[string]any); ok {
		return sites
	}
	return nil
}

func normalizeProxyUpstream(upstream, mode string) string {
	upstream = strings.TrimSpace(upstream)
	scheme := ""
	for _, candidate := range []string{"http://", "https://"} {
		if strings.HasPrefix(upstream, candidate) {
			scheme = candidate
			upstream = strings.TrimPrefix(upstream, candidate)
			break
		}
	}
	if mode != "docker" {
		return scheme + upstream
	}
	for _, prefix := range []string{"127.0.0.1:", "localhost:"} {
		if strings.HasPrefix(upstream, prefix) {
			return scheme + "host.docker.internal:" + strings.TrimPrefix(upstream, prefix)
		}
	}
	return scheme + upstream
}

// routeMeshOnlySitesOverWireguard points a docker proxy's mesh-only sites at
// the host's WireGuard address. The container reaches host loopback services
// through the Docker gateway (host.docker.internal), and a mesh-only or
// Compose-deployed service does not listen there; its WireGuard listener is
// reachable from the container and, like loopback, is closed to the LAN.
func routeMeshOnlySitesOverWireguard(serviceName string, sites []proxySite, host inventory.Host) ([]proxySite, error) {
	wireguardIP := strings.TrimSpace(host.WireguardIP)
	for i := range sites {
		if !sites[i].MeshOnly {
			continue
		}
		scheme, hostPort := splitUpstreamScheme(sites[i].Upstream)
		upstreamHost, port, err := net.SplitHostPort(hostPort)
		if err != nil || upstreamHost != "host.docker.internal" {
			continue
		}
		if wireguardIP == "" {
			return nil, fmt.Errorf("%s: site %s fronts a service that listens only on loopback and the WireGuard address, and a docker-mode %s cannot reach host loopback; host %s needs a wireguard_ip, or run %s in native mode",
				serviceName, sites[i].Name, serviceName, host.Name, serviceName)
		}
		sites[i].Upstream = scheme + net.JoinHostPort(wireguardIP, port)
	}
	return sites, nil
}

func nginxProxyPassTarget(upstream string) string {
	if strings.HasPrefix(upstream, "http://") || strings.HasPrefix(upstream, "https://") {
		return upstream
	}
	return "http://" + upstream
}

func normalizePathPrefixes(site map[string]any) []string {
	paths := stringSliceValue(site["path_prefixes"])
	if len(paths) == 0 {
		if path := stringValue(site["path_prefix"]); path != "" {
			paths = []string{path}
		}
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		out = append(out, path)
	}
	return out
}

func proxySitesNeedHTTPS(serviceName string, sites []proxySite) bool {
	for _, site := range sites {
		if serviceName == "caddy" && site.TLSMode != "off" {
			return true
		}
		if site.TLSMode == "files" {
			return true
		}
	}
	return false
}

func proxySiteVolumeMounts(sites []proxySite) []string {
	seen := map[string]struct{}{}
	var mounts []string
	for _, site := range sites {
		for _, path := range []string{site.TLSCertPath, site.TLSKeyPath} {
			if path == "" || !filepath.IsAbs(path) {
				continue
			}
			dir := filepath.Dir(path)
			if _, ok := seen[dir]; ok {
				continue
			}
			seen[dir] = struct{}{}
			mounts = append(mounts, dir)
		}
	}
	return mounts
}

func stringValue(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func stringSliceValue(v any) []string {
	switch typed := v.(type) {
	case []string:
		out := append([]string{}, typed...)
		return sortedNonEmptyStrings(out)
	case []interface{}:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return sortedNonEmptyStrings(out)
	default:
		return nil
	}
}

func sortedNonEmptyStrings(values []string) []string {
	out := values[:0]
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func metaInt(metadata map[string]any, key string) int {
	switch v := metadata[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
