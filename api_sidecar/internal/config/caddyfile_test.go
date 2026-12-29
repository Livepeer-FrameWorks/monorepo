package config

import (
	"regexp"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func baseParams() CaddyfileParams {
	return CaddyfileParams{
		Bundles: []CaddyfileBundle{
			{
				SiteAddress: "*.media-us-1.frameworks.network",
				TLSCertPath: "/etc/frameworks/certs/bundles/cluster_media-us-1.crt",
				TLSKeyPath:  "/etc/frameworks/certs/bundles/cluster_media-us-1.key",
			},
			{
				SiteAddress: "acme.cdn.frameworks.network *.acme.cdn.frameworks.network",
				TLSCertPath: "/etc/frameworks/certs/bundles/tenant_acme.crt",
				TLSKeyPath:  "/etc/frameworks/certs/bundles/tenant_acme.key",
			},
		},
		CaddyAdminAddr:   "localhost:2019",
		HelmsmanUpstream: "localhost:18007",
		MistUpstream:     "mistserver:8080",
		MaintenanceRoot:  "/etc/caddy",
	}
}

// Native macOS edges keep the Caddyfile, and the maintenance page the edge
// role installs beside it, outside /etc/caddy; the upstream error handler
// must read the page from the Caddyfile's directory.
func TestCaddyfileForSeedServesMaintenancePageFromCaddyfileDir(t *testing.T) {
	appconfigtest.Setenv(t, "CADDY_CONFIG_PATH", "/usr/local/etc/frameworks/Caddyfile")
	seed := &ipcpb.ConfigSeed{
		Site:       &ipcpb.SiteConfig{SiteAddress: "*.media-eu.example.com", EdgeDomain: "edge-1.media-eu.example.com"},
		TlsBundles: []*ipcpb.TLSCertBundle{{BundleId: "cluster_media-eu", SiteAddresses: []string{"*.media-eu.example.com"}}},
	}
	out, err := RenderCaddyfile(caddyfileParamsForSeed(seed, composeCaddyBundles(seed)))
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if want := "root * \"/usr/local/etc/frameworks\"\n\t\t\trewrite * /maintenance.html"; !strings.Contains(out, want) {
		t.Fatalf("upstream error handler does not serve the page from the Caddyfile's directory:\n%s", out)
	}

	p := baseParams()
	p.MaintenanceRoot = "/Users/edge op/.config/frameworks"
	out, err = RenderCaddyfile(p)
	if err != nil || !strings.Contains(out, `root * "/Users/edge op/.config/frameworks"`) {
		t.Fatalf("a root with a space must render as one quoted token: err=%v", err)
	}
	for _, bad := range []string{"", "caddy", "/etc/{caddy}", "/etc/\"caddy"} {
		p.MaintenanceRoot = bad
		if _, err := RenderCaddyfile(p); err == nil {
			t.Fatalf("maintenance root %q rendered; want an error", bad)
		}
	}
}

func TestRenderCaddyfile_MistAdminRouteRenderedWhenEdgeDomainSet(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	if !strings.Contains(out, "@mist_admin {") {
		t.Errorf("expected @mist_admin matcher block; got:\n%s", out)
	}
	if !strings.Contains(out, "host edge-us-1.media-us-1.frameworks.network") {
		t.Errorf("expected host matcher pinned to the edge domain; got:\n%s", out)
	}
	if !strings.Contains(out, "path /_mist-session /_mist /_mist/*") {
		t.Errorf("expected path /_mist-session /_mist /_mist/* inside the matcher; got:\n%s", out)
	}
	if !strings.Contains(out, "handle @mist_admin {") {
		t.Errorf("expected handle @mist_admin block referencing the matcher; got:\n%s", out)
	}
}

func TestRenderCaddyfile_RedactsPublishingCredentialsFromAllLogs(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	// The global loggers cover runtime and handler-error events. The site logger covers access
	// events. All must apply the same filter because each event class can carry the publishing
	// credential in its request URI.
	filters := caddyURIRegexpFilters(t, out)
	if len(filters) != 3 {
		t.Fatalf("publishing credential filter count = %d, want 3; rendered:\n%s", len(filters), out)
	}
	for _, f := range filters {
		for uri, want := range map[string]string{
			"/webrtc/sk_live":          "/webrtc/REDACTED",
			"/ingest/sk_live?proto=1":  "/ingest/REDACTED?proto=1",
			"/sk_live.mkv":             "/REDACTED.mkv",
			"/view/sk_live.mkv":        "/view/REDACTED.mkv",
			"/sk_live.webm":            "/REDACTED.webm",
			"/view/hls/pb/index.m3u8":  "/view/hls/pb/index.m3u8",
			"/hls/playback/index.m3u8": "/hls/playback/index.m3u8",
		} {
			if got := f.re.ReplaceAllString(uri, f.replacement); got != want {
				t.Errorf("filter %q %q: %s logged as %s, want %s", f.re, f.replacement, uri, got, want)
			}
		}
	}
	if strings.Contains(out, "format json") {
		t.Fatalf("unfiltered JSON logger can expose publishing credentials; rendered:\n%s", out)
	}
}

func TestRenderCaddyfile_MistAdminRouteAbsentWhenEdgeDomainEmpty(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = ""

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if strings.Contains(out, "_mist") {
		t.Errorf("did not expect any _mist tokens when EdgeDomain is empty; got:\n%s", out)
	}
	if strings.Contains(out, "@mist_admin") {
		t.Errorf("did not expect @mist_admin matcher when EdgeDomain is empty; got:\n%s", out)
	}
}

func TestRenderCaddyfile_MistAdminUsesHandleNotHandlePath(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	// Caddy must preserve the /_mist prefix — Helmsman strips it. Using
	// handle_path here would cause the prefix to be stripped at the Caddy
	// hop, which breaks the prefix-strip-and-forward contract Helmsman
	// owns and which Mist's relative-path LSP frontend depends on.
	if strings.Contains(out, "handle_path /_mist") {
		t.Errorf("must use 'handle', not 'handle_path', for /_mist; got:\n%s", out)
	}
}

func TestRenderCaddyfile_MistAdminRouteIsHostMatchedNotBare(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	// The route MUST be reached via the @mist_admin matcher (which carries
	// the host clause), never via a bare path handler that any wildcard
	// bundle host would match. A bare `handle /_mist*` in common_handlers
	// would silently inherit the admin surface onto every tenant /
	// customer site that imports common_handlers.
	matcherOccurrences := strings.Count(out, "@mist_admin")
	if matcherOccurrences < 2 {
		t.Fatalf("expected @mist_admin to appear in both matcher definition and handle; got %d occurrences", matcherOccurrences)
	}
	if strings.Count(out, "path /_mist-session /_mist /_mist/*") != 1 {
		t.Errorf("expected exactly one host-matched mist admin path matcher; rendered:\n%s", out)
	}
	for _, forbidden := range []string{"handle /_mist", "handle_path /_mist", "route /_mist"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("admin route must only use the host-matched @mist_admin matcher; found %q in:\n%s", forbidden, out)
		}
	}
}

// Helmsman's Mist trigger handlers answer only the local MistServer; a public
// route to them lets anyone forge this node's triggers to Foghorn.
func TestRenderCaddyfile_DoesNotExposeHelmsmanWebhooks(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if strings.Contains(out, "/webhooks") {
		t.Fatalf("rendered Caddyfile routes /webhooks to Helmsman's Mist trigger handlers:\n%s", out)
	}
}

func TestRenderCaddyfile_MistAdminReverseProxiesToHelmsman(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	p.HelmsmanUpstream = "127.0.0.1:18007"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	// Sanity: the handle for @mist_admin proxies to Helmsman, not to Mist
	// (operators must hit the auth boundary, never go straight to Mist).
	handleStart := strings.Index(out, "handle @mist_admin {")
	if handleStart < 0 {
		t.Fatalf("missing handle @mist_admin block; got:\n%s", out)
	}
	handleEnd := strings.Index(out[handleStart:], "}")
	if handleEnd < 0 {
		t.Fatalf("unterminated handle @mist_admin block; got:\n%s", out)
	}
	body := out[handleStart : handleStart+handleEnd]
	if !strings.Contains(body, "reverse_proxy 127.0.0.1:18007") {
		t.Errorf("expected reverse_proxy to helmsman upstream inside handle; got body:\n%s", body)
	}
	if strings.Contains(body, "mistserver") {
		t.Errorf("admin handle must not proxy directly to mistserver; got body:\n%s", body)
	}
}

func TestRenderCaddyfile_EdgeHealthRouteIsHostMatched(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	p.HelmsmanUpstream = "127.0.0.1:18007"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if !strings.Contains(out, "@edge_health {") {
		t.Fatalf("expected @edge_health matcher; got:\n%s", out)
	}
	if !strings.Contains(out, "host edge-us-1.media-us-1.frameworks.network") {
		t.Fatalf("expected edge health matcher pinned to edge host; got:\n%s", out)
	}
	if !strings.Contains(out, "path /health") {
		t.Fatalf("expected /health path matcher; got:\n%s", out)
	}
	handleStart := strings.Index(out, "handle @edge_health {")
	if handleStart < 0 {
		t.Fatalf("missing handle @edge_health block; got:\n%s", out)
	}
	handleEnd := strings.Index(out[handleStart:], "}")
	if handleEnd < 0 {
		t.Fatalf("unterminated handle @edge_health block; got:\n%s", out)
	}
	body := out[handleStart : handleStart+handleEnd]
	if !strings.Contains(body, "reverse_proxy 127.0.0.1:18007") {
		t.Fatalf("edge health must proxy to Helmsman; got body:\n%s", body)
	}
	if strings.Contains(out, "handle /health") || strings.Contains(out, "handle_path /health") {
		t.Fatalf("/health must be host-matched through @edge_health; got:\n%s", out)
	}
}

// noSNISite returns the body of the rendered catch-all "https://" site, or
// false when none is rendered.
func noSNISite(t *testing.T, caddyfile string) (string, bool) {
	t.Helper()
	if strings.Count(caddyfile, "\nhttps:// {") > 1 {
		t.Fatalf("more than one catch-all site rendered:\n%s", caddyfile)
	}
	_, block, ok := strings.Cut(caddyfile, "\nhttps:// {\n")
	if !ok {
		return "", false
	}
	block, _, _ = strings.Cut(block, "\n}\n")
	return block, true
}

func globalOptions(caddyfile string) string {
	global, _, _ := strings.Cut(caddyfile, "\n}\n")
	return global
}

// Navigator's Cloudflare monitor dials the origin IP over TLS without SNI.
// Caddy picks a loaded certificate only through the SNI-matched policy of its
// site, so the edge's loaded certificate must also be loaded by a catch-all
// site; default_sni would never reach it. TestEdgeCaddyfile_NoSNIHandshake_RealCaddy
// (caddy_verify) proves the handshake against real Caddy.
func TestRenderCaddyfile_NoSNIClientGetsLoadedEdgeCertificate(t *testing.T) {
	p := baseParams()
	// The bundle serving the edge domain is not the first one.
	p.Bundles[0], p.Bundles[1] = p.Bundles[1], p.Bundles[0]
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	site, ok := noSNISite(t, out)
	if !ok {
		t.Fatalf("no catch-all site for SNI-less clients:\n%s", out)
	}
	wantTLS := "tls /etc/frameworks/certs/bundles/cluster_media-us-1.crt /etc/frameworks/certs/bundles/cluster_media-us-1.key"
	var lines []string
	for line := range strings.SplitSeq(site, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 2 || lines[0] != wantTLS || lines[1] != "respond 421" {
		t.Fatalf("catch-all site = %q, want [%q \"respond 421\"]", lines, wantTLS)
	}
	if strings.Contains(globalOptions(out), "default_sni") {
		t.Fatalf("default_sni cannot select a loaded certificate and must not be rendered:\n%s", globalOptions(out))
	}
}

// An exact site address for the edge domain wins over a wildcard covering it,
// as Caddy's own certificate selection does.
func TestRenderCaddyfile_NoSNIPrefersExactEdgeDomainBundle(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	p.Bundles = append(p.Bundles, CaddyfileBundle{
		SiteAddress: p.EdgeDomain,
		TLSCertPath: "/etc/frameworks/certs/bundles/edge.crt",
		TLSKeyPath:  "/etc/frameworks/certs/bundles/edge.key",
	})

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	site, ok := noSNISite(t, out)
	if !ok || !strings.Contains(site, "tls /etc/frameworks/certs/bundles/edge.crt /etc/frameworks/certs/bundles/edge.key") {
		t.Fatalf("catch-all site does not load the exact edge bundle:\n%s", out)
	}
}

// A managed certificate is cached under the site address it was obtained for,
// and default_sni is an exact cache lookup, so it names that address. A
// catch-all site could never obtain a certificate of its own.
func TestRenderCaddyfile_NoSNIClientGetsManagedEdgeCertificate(t *testing.T) {
	for _, tc := range []struct {
		name, siteAddress string
	}{
		{name: "edge domain site", siteAddress: "edge-us-1.media-us-1.frameworks.network"},
		{name: "wildcard site", siteAddress: "*.media-us-1.frameworks.network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := baseParams()
			p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
			p.Bundles = []CaddyfileBundle{p.Bundles[1], {SiteAddress: tc.siteAddress}}

			out, err := RenderCaddyfile(p)
			if err != nil {
				t.Fatalf("RenderCaddyfile: %v", err)
			}
			if _, ok := noSNISite(t, out); ok {
				t.Fatalf("catch-all site rendered for a managed certificate:\n%s", out)
			}
			global := globalOptions(out)
			if got := strings.Count(global, "default_sni"); got != 1 || !strings.Contains(global, "\tdefault_sni "+tc.siteAddress+"\n") {
				t.Fatalf("global options want default_sni %s once; got:\n%s", tc.siteAddress, global)
			}
		})
	}
}

func TestRenderCaddyfile_NoSNIUnchangedWhenNoBundleServesEdgeDomain(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-eu-1.frameworks.network"

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if _, ok := noSNISite(t, out); ok || strings.Contains(globalOptions(out), "default_sni") {
		t.Fatalf("no bundle serves the edge domain, yet an SNI-less fallback is rendered:\n%s", out)
	}
}

func TestRenderCaddyfile_EdgeHealthAbsentWhenEdgeDomainEmpty(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = ""

	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if strings.Contains(out, "edge_health") || strings.Contains(out, "path /health") {
		t.Fatalf("did not expect edge health route without EdgeDomain; got:\n%s", out)
	}
	if _, ok := noSNISite(t, out); ok || strings.Contains(globalOptions(out), "default_sni") {
		t.Fatalf("did not expect an SNI-less fallback without EdgeDomain; got:\n%s", out)
	}
}

func TestRenderCaddyfile_ViewRouteStripsPrefixForMist(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	if !strings.Contains(out, "handle_path /view/* {") {
		t.Fatalf("expected /view route to strip prefix before proxying to Mist; got:\n%s", out)
	}
	if strings.Contains(out, "handle /view/* {") {
		t.Fatalf("must not preserve /view prefix when proxying to Mist; got:\n%s", out)
	}
	if !strings.Contains(out, "header_up X-Mst-Path {scheme}://{host}/view/") {
		t.Fatalf("expected X-Mst-Path public base header for Mist; got:\n%s", out)
	}
	for _, headerName := range []string{
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Origin",
		"Access-Control-Expose-Headers",
		"Access-Control-Allow-Credentials",
		"Access-Control-Max-Age",
		"Access-Control-Request-Headers",
		"Access-Control-Request-Method",
	} {
		if !strings.Contains(out, "header_down -"+headerName) {
			t.Fatalf("expected /view proxy to strip Mist upstream CORS header %s; got:\n%s", headerName, out)
		}
	}
	for _, headerName := range []string{
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Origin",
		"Access-Control-Expose-Headers",
	} {
		if !strings.Contains(out, "\t\t\t"+headerName) {
			t.Fatalf("expected /view route to own CORS response header %s; got:\n%s", headerName, out)
		}
		if strings.Contains(out, "header_down "+headerName) {
			t.Fatalf("expected /view proxy to set CORS outside header_down for %s; got:\n%s", headerName, out)
		}
	}
}

func TestRenderCaddyfile_MediaRoutesExposeCorsHeaders(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}

	for _, want := range []string{"Access-Control-Allow-Origin \"*\"", "respond \"\" 204"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected the /view route to contain %q; got:\n%s", want, out)
		}
	}
}

// Thumbnails are served on their cluster's Chandler host. An edge has no
// Chandler to send /assets to.
func TestRenderCaddyfile_HasNoAssetsRoute(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	for _, unwanted := range []string{"/assets", "chandler"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("the edge's Caddyfile contains %q:\n%s", unwanted, out)
		}
	}
}

// Caddy's /load warns "Caddyfile input is not formatted" when the input
// differs from caddy fmt output, which collapses runs of blank lines.
func TestRenderCaddyfileHasNoRepeatedBlankLines(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	p.AcmeEmail = "ops@frameworks.network"
	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if index := strings.Index(out, "\n\n\n"); index >= 0 {
		line := strings.Count(out[:index], "\n") + 2
		t.Fatalf("repeated blank lines at line %d:\n%s", line, out)
	}
	for _, bundle := range p.Bundles {
		if !strings.Contains(out, "}\n\n"+bundle.SiteAddress+" {") {
			t.Fatalf("site block %q is not separated by one blank line:\n%s", bundle.SiteAddress, out)
		}
	}
}

// The edge's Caddy can serve with its internal CA; that CA's root must never be
// installed into the host's system trust store.
func TestRenderCaddyfile_KeepsInternalCAOutOfSystemTrust(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	global := out
	if end := strings.Index(out, "\n}\n"); end >= 0 {
		global = out[:end]
	}
	if !strings.Contains(global, "skip_install_trust") {
		t.Fatalf("global options do not set skip_install_trust:\n%s", global)
	}
}

// artifactRelayHosts returns the host matcher of the rendered @artifact_relay
// route, the only route that hands /internal/artifact/* to Helmsman.
func artifactRelayHosts(t *testing.T, caddyfile string) []string {
	t.Helper()
	_, block, ok := strings.Cut(caddyfile, "@artifact_relay {")
	if !ok {
		t.Fatalf("no @artifact_relay route rendered:\n%s", caddyfile)
	}
	block, _, _ = strings.Cut(block, "}")
	for line := range strings.SplitSeq(block, "\n") {
		if hosts, found := strings.CutPrefix(strings.TrimSpace(line), "host "); found {
			return strings.Fields(hosts)
		}
	}
	t.Fatalf("@artifact_relay has no host matcher:\n%s", block)
	return nil
}

// Foghorn addresses peer relay reads to the ConfigSeed's Site.EdgeDomain, so
// the Caddyfile rendered from that seed must route /internal/artifact/* for
// exactly that host and not for the EDGE_PUBLIC_URL playback host the node
// advertises as its base URL.
func TestCaddyfileForSeedRoutesArtifactRelayOnSeededEdgeDomainOnly(t *testing.T) {
	const edgeDomain = "edge-fw-stg-edge-eu.staging-media-eu.example.com"
	seed := &ipcpb.ConfigSeed{
		NodeId: "fw-stg-edge-eu",
		Site: &ipcpb.SiteConfig{
			SiteAddress: "*.staging-media-eu.example.com",
			EdgeDomain:  edgeDomain,
			PoolDomain:  "edge.staging-media-eu.example.com",
		},
		TlsBundles: []*ipcpb.TLSCertBundle{{
			BundleId:      "cluster_staging-media-eu",
			SiteAddresses: []string{"*.staging-media-eu.example.com"},
		}},
	}
	out, err := RenderCaddyfile(caddyfileParamsForSeed(seed, composeCaddyBundles(seed)))
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	hosts := artifactRelayHosts(t, out)
	if len(hosts) != 1 || hosts[0] != edgeDomain {
		t.Fatalf("@artifact_relay hosts = %v, want exactly [%s]", hosts, edgeDomain)
	}
}

// Caddy's reverse_proxy already sets X-Forwarded-For to the client address and
// X-Forwarded-Proto to the scheme when no trusted_proxies are configured, and
// warns on every config load about explicit copies of those defaults.
func TestRenderCaddyfile_NoRedundantForwardedHeaders(t *testing.T) {
	p := baseParams()
	p.EdgeDomain = "edge-us-1.media-us-1.frameworks.network"
	out, err := RenderCaddyfile(p)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	for _, line := range []string{"header_up X-Forwarded-Proto", "header_up X-Forwarded-For"} {
		if strings.Contains(out, line) {
			t.Fatalf("rendered Caddyfile repeats a reverse_proxy default %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "trusted_proxies") {
		t.Fatal("trusted_proxies changes the forwarded-header defaults this route relies on")
	}
}

type caddyURIFilter struct {
	re          *regexp.Regexp
	replacement string
}

// caddyURIRegexpFilters extracts every request>uri regexp log filter from a
// rendered Caddyfile, so the test applies exactly what Caddy would apply.
func caddyURIRegexpFilters(t *testing.T, caddyfile string) []caddyURIFilter {
	t.Helper()
	line := regexp.MustCompile(`request>uri regexp "([^"]+)" "([^"]+)"`)
	var filters []caddyURIFilter
	for _, m := range line.FindAllStringSubmatch(caddyfile, -1) {
		filters = append(filters, caddyURIFilter{re: regexp.MustCompile(m[1]), replacement: m[2]})
	}
	return filters
}

// A request that carries a client-streamed body cannot be replayed, so a pooled
// upstream connection that a shutting-down Mist output closes under it fails
// the request with 502. Every route that proxies such a request to Mist must
// dial a fresh connection; reads keep their pool.
func TestRenderCaddyfile_MistRequestsWithBodyNeverReusePooledConnections(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	const withBody = "not method GET HEAD OPTIONS"

	snippet := caddyBlock(t, out, "(mist_view_proxy) {")
	if !strings.Contains(snippet, "reverse_proxy mistserver:8080 {") || !strings.Contains(snippet, "keepalive {args[0]}") {
		t.Fatalf("mist_view_proxy must take the upstream keepalive as its argument:\n%s", snippet)
	}

	view := caddyBlock(t, out, "handle_path /view/* {")
	if !strings.Contains(view, "@view_with_body "+withBody) {
		t.Fatalf("/view route must match requests with a body as %q:\n%s", withBody, view)
	}
	if got := caddyBlock(t, view, "handle @view_with_body {"); strings.TrimSpace(got) != "import mist_view_proxy off" {
		t.Fatalf("/view requests with a body proxy with %q, want keepalive off", strings.TrimSpace(got))
	}
	if got := caddyBlock(t, view, "handle {"); strings.TrimSpace(got) != "import mist_view_proxy 64s" {
		t.Fatalf("/view reads proxy with %q, want the 64s keepalive pool", strings.TrimSpace(got))
	}
	if strings.Contains(view, "reverse_proxy") {
		t.Fatalf("/view route proxies to Mist outside mist_view_proxy:\n%s", view)
	}

	common := caddyBlock(t, out, "(common_handlers) {")
	if !strings.Contains(common, "\t@mist_with_body "+withBody+"\n") {
		t.Fatalf("site fallback must match requests with a body as %q:\n%s", withBody, common)
	}
	fallback := caddyBlock(t, common, "reverse_proxy @mist_with_body mistserver:8080 {")
	if !strings.Contains(fallback, "keepalive off") {
		t.Fatalf("site fallback proxies requests with a body over pooled connections:\n%s", fallback)
	}
	if !strings.Contains(common, "\treverse_proxy mistserver:8080\n") {
		t.Fatalf("site fallback for reads is missing:\n%s", common)
	}
	for line := range strings.SplitSeq(common, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "reverse_proxy mistserver:8080") && strings.Count(line, "\t") != 1 {
			t.Fatalf("Mist is proxied from a nested route that bypasses the body guard: %q\n%s", line, common)
		}
	}
}

// Caddy logs a handler error that handle_errors answers at DEBUG, so without a
// DEBUG logger for http.log.error a 502 served as the maintenance page records
// no transport error.
func TestRenderCaddyfile_LogsHandledUpstreamErrors(t *testing.T) {
	out, err := RenderCaddyfile(baseParams())
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	global := caddyBlock(t, out, "{")
	errLog := caddyBlock(t, global, "log handler_errors {")
	for _, want := range []string{"output stdout", "level DEBUG", "include http.log.error", "format filter {"} {
		if !strings.Contains(errLog, want) {
			t.Fatalf("handler error logger lacks %q:\n%s", want, errLog)
		}
	}
	if defaultLog := caddyBlock(t, global, "log {"); !strings.Contains(defaultLog, "exclude http.log.error") {
		t.Fatalf("default logger must leave http.log.error to the handler error logger:\n%s", defaultLog)
	}
}

// caddyBlock returns the body of the first block in caddyfile whose opening
// line, trimmed, is header.
func caddyBlock(t *testing.T, caddyfile, header string) string {
	t.Helper()
	lines := strings.Split(caddyfile, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != header {
			continue
		}
		depth := 1
		for j := i + 1; j < len(lines); j++ {
			trimmed := strings.TrimSpace(lines[j])
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			depth += strings.Count(trimmed, "{") - strings.Count(trimmed, "}")
			if depth == 0 {
				return strings.Join(lines[i+1:j], "\n")
			}
		}
		t.Fatalf("block %q is not closed:\n%s", header, caddyfile)
	}
	t.Fatalf("block %q not found:\n%s", header, caddyfile)
	return ""
}

// A native edge serves Caddy's admin API on a unix socket that only the caddy
// group reaches; the TCP port vmagent scrapes then carries the metrics and
// nothing that reconfigures Caddy. The edge image keeps no TCP listener at all.
func TestCaddyfileForSeed_SocketAdminServesOnlyMetricsOnLoopback(t *testing.T) {
	seed := &ipcpb.ConfigSeed{
		Site:       &ipcpb.SiteConfig{SiteAddress: "*.media-eu.example.com", EdgeDomain: "edge-1.media-eu.example.com"},
		TlsBundles: []*ipcpb.TLSCertBundle{{BundleId: "cluster_media-eu", SiteAddresses: []string{"*.media-eu.example.com"}}},
	}
	render := func(t *testing.T) string {
		t.Helper()
		out, err := RenderCaddyfile(caddyfileParamsForSeed(seed, composeCaddyBundles(seed)))
		if err != nil {
			t.Fatalf("RenderCaddyfile: %v", err)
		}
		return out
	}
	const metricsSite = "http://127.0.0.1:2019 {\n\tbind 127.0.0.1\n\thandle /metrics {\n\t\tmetrics\n\t}\n\trespond 404\n}\n"

	t.Run("native", func(t *testing.T) {
		appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
		appconfigtest.Setenv(t, "CADDY_ADMIN_SOCKET", "/run/caddy/admin.sock")
		out := render(t)
		if !strings.Contains(out, "\tadmin unix//run/caddy/admin.sock|0660\n") {
			t.Fatalf("admin API is not on the unix socket:\n%s", out)
		}
		if !strings.Contains(out, metricsSite) {
			t.Fatalf("no loopback metrics-only site:\n%s", out)
		}
	})
	t.Run("container", func(t *testing.T) {
		appconfigtest.Setenv(t, "DEPLOY_MODE", "container")
		appconfigtest.Setenv(t, "CADDY_ADMIN_SOCKET", "/run/caddy/admin.sock")
		if out := render(t); strings.Contains(out, "2019") {
			t.Fatalf("the edge image renders a TCP listener on 2019:\n%s", out)
		}
	})
	t.Run("tcp admin", func(t *testing.T) {
		appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
		appconfigtest.Setenv(t, "CADDY_ADMIN_URL", "http://localhost:2019")
		out := render(t)
		if strings.Contains(out, "http://127.0.0.1:2019") {
			t.Fatalf("a metrics site would collide with the TCP admin API, which serves metrics itself:\n%s", out)
		}
	})
}
