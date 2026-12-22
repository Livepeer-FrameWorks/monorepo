package provisioner

import (
	"context"
	"maps"

	"frameworks/cli/pkg/inventory"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
)

func nginxRoleVars(_ context.Context, _ inventory.Host, config ServiceConfig, _ RoleBuildHelpers) (map[string]any, error) {
	port := config.Port
	if port == 0 {
		port = ServicePorts["nginx"]
	}
	httpsPort := metaInt(config.Metadata, "https_port")
	if httpsPort == 0 {
		httpsPort = 443
	}
	vars := map[string]any{
		"nginx_http_port":        port,
		"nginx_public_http_port": metaIntOrDefault(config.Metadata, "public_http_port", 80),
		"nginx_https_port":       httpsPort,
		"nginx_sites":            proxySiteMapsForMode(config.Metadata, "native"),
		// Authoritative source for the on-host paths Privateer also writes
		// to. The Ansible role has matching defaults so molecule and
		// standalone invocations still work, but in CLI-driven runs these
		// values from pkg/ingress always win.
		"nginx_ingress_tls_root":          ingress.TLSRoot,
		"nginx_ingress_reader_group":      ingress.ReaderGroup,
		"nginx_tenant_alias_applied_path": ingress.TenantAliasAppliedPath,
		"nginx_ingress_reload_trigger":    ingress.ReloadTrigger,
		"nginx_credential_uri_map":        nginxMapVar(ingress.NginxCredentialURIMap()),
		"nginx_stream_key_map":            nginxMapVar(ingress.NginxStreamKeyMap()),
		"nginx_credential_path_prefixes":  ingress.CredentialPathPrefixes(),
		"nginx_private_paths":             ingress.PrivatePaths(),
	}
	if tap, ok := config.Metadata["tenant_alias_playback"].(map[string]any); ok && len(tap) > 0 {
		enabled := map[string]any{"enabled": true}
		maps.Copy(enabled, tap)
		vars["nginx_tenant_alias_playback"] = enabled
	}
	return vars, nil
}

// nginxMapVar renders pkg/ingress log redaction map entries as the nginx
// role's variables take them.
func nginxMapVar(entries []ingress.NginxMapEntry) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{"regex": e.Regex, "value": e.Value})
	}
	return out
}
