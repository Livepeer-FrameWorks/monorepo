package provisioner

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"

	repografana "github.com/Livepeer-FrameWorks/monorepo/pkg/grafana"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"golang.org/x/crypto/bcrypt"
)

// NodeExporterArtifact is the release-manifest infrastructure entry pinning
// the host exporter installed beside every vmagent and edge vmagent.
const NodeExporterArtifact = "node-exporter"

// NodeExporterPort is the loopback port node_exporter serves on; only the
// host-local vmagent scrapes it. Not the upstream 9100, which is the
// yb-tserver RPC port.
const NodeExporterPort = servicedefs.NodeExporterPort

// prometheusStackRoleVars maps observability.* manifest entries into the
// prometheus_stack role vars. The CLI passes one component per call
// (prometheus, victoriametrics, vmagent, vmauth, vmalert, alertmanager) and the
// role dispatches on prometheus_stack_components.
func prometheusStackRoleVars(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error) {
	component := metaString(config.Metadata, "component")
	if component == "" {
		component = metaString(config.Metadata, "service_name")
	}

	components := []string{component}
	if component == "vmagent" {
		// Every vmagent host carries the host exporter and crash scan that the
		// host alert rules read; vmagent scrapes it on loopback.
		components = []string{"node_exporter", "vmagent"}
	}
	vars := map[string]any{
		"prometheus_stack_components": components,
		// VictoriaMetrics, vmauth and Alertmanager answer local callers on
		// loopback and vmagents, vmalert, Grafana and Quartermaster on other
		// hosts on the WireGuard address; vmagent and vmalert are loopback only.
		"prometheus_stack_listen_addrs": loopbackAndMeshAddrs(host),
	}

	_, arch, err := helpers.DetectRemoteOS(ctx, host)
	if err == nil {
		archKey := "linux-" + arch
		channel := platformChannelFromMetadata(config.Metadata)
		// For the VM-flavor components, resolve pinned artifacts.
		switch component {
		case "victoriametrics":
			if art, err := helpers.ResolveArtifact("victoriametrics", archKey, channel, config.Metadata); err == nil {
				vars["victoriametrics_artifact_url"] = art.URL
				vars["victoriametrics_artifact_checksum"] = art.Checksum
				vars["victoriametrics_version"] = releaseVersion(config.Version, art.Version)
			}
		case "vmagent":
			if art, err := helpers.ResolveArtifact("vmagent", archKey, channel, config.Metadata); err == nil {
				vars["vmagent_artifact_url"] = art.URL
				vars["vmagent_artifact_checksum"] = art.Checksum
				vars["vmagent_version"] = releaseVersion(config.Version, art.Version)
			}
			if art, err := helpers.ResolveArtifact(NodeExporterArtifact, archKey, channel, config.Metadata); err == nil {
				vars["node_exporter_artifact_url"] = art.URL
				vars["node_exporter_artifact_checksum"] = art.Checksum
				vars["node_exporter_version"] = art.Version
			}
		case "vmauth":
			if art, err := helpers.ResolveArtifact("vmauth", archKey, channel, config.Metadata); err == nil {
				vars["vmauth_artifact_url"] = art.URL
				vars["vmauth_artifact_checksum"] = art.Checksum
				vars["vmauth_version"] = releaseVersion(config.Version, art.Version)
			}
		case "vmalert":
			if art, err := helpers.ResolveArtifact("vmalert", archKey, channel, config.Metadata); err == nil {
				vars["vmalert_artifact_url"] = art.URL
				vars["vmalert_artifact_checksum"] = art.Checksum
				vars["vmalert_version"] = releaseVersion(config.Version, art.Version)
			}
		case "alertmanager":
			if art, err := helpers.ResolveArtifact("alertmanager", archKey, channel, config.Metadata); err == nil {
				vars["alertmanager_artifact_url"] = art.URL
				vars["alertmanager_artifact_checksum"] = art.Checksum
				vars["alertmanager_version"] = releaseVersion(config.Version, art.Version)
			}
		case "prometheus":
			if v := releaseVersion(config.Version, metaString(config.Metadata, "version")); v != "" {
				vars["prometheus_version"] = v
			}
		}
	}

	switch component {
	case "victoriametrics":
		password := strings.TrimSpace(config.EnvVars[credentials.VictoriaMetricsAuthPasswordKey])
		if err := credentials.ValidateVictoriaMetricsAuth(password); err != nil {
			return nil, err
		}
		vars["victoriametrics_auth_username"] = credentials.VictoriaMetricsAuthUsername
		vars["victoriametrics_auth_password"] = password
		if retention := strings.TrimSpace(config.EnvVars["VM_RETENTION_PERIOD"]); retention != "" {
			vars["victoriametrics_retention_period"] = retention
		}
	case "vmagent":
		vars["node_exporter_port"] = NodeExporterPort
		if targets, ok := config.Metadata["scrape_targets"]; ok {
			withAuth, err := vmagentScrapeTargetsWithAuth(targets, config.EnvVars)
			if err != nil {
				return nil, err
			}
			vars["vmagent_scrape_targets"] = withAuth
		}
		if labels, ok := config.Metadata["external_labels"]; ok {
			vars["vmagent_external_labels"] = labels
		}
		if interval := strings.TrimSpace(config.EnvVars["VMAGENT_SCRAPE_INTERVAL"]); interval != "" {
			vars["vmagent_scrape_interval"] = interval
		}
		if rw := firstNonEmpty(
			metaString(config.Metadata, "remote_write_url"),
			config.EnvVars["VMAGENT_REMOTE_WRITE_URL"],
		); rw != "" {
			vars["vmagent_remote_write_url"] = rw
		}
		if username := strings.TrimSpace(config.EnvVars["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"]); username != "" {
			vars["vmagent_remote_write_basic_auth_username"] = username
		}
		if password := strings.TrimSpace(config.EnvVars["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"]); password != "" {
			vars["vmagent_remote_write_basic_auth_password"] = password
		}
	case "vmauth":
		if username := strings.TrimSpace(config.EnvVars["VM_HTTP_AUTH_USERNAME"]); username != "" {
			vars["vmauth_username"] = username
		}
		if password := strings.TrimSpace(config.EnvVars["VM_HTTP_AUTH_PASSWORD"]); password != "" {
			vars["vmauth_password"] = password
		}
		if upstream := vmauthUpstreamURL(config.EnvVars); upstream != "" {
			vars["vmauth_upstream_url"] = upstream
		}
		// vmauth authenticates its upstream requests to VictoriaMetrics with
		// VictoriaMetrics' own credential; its callers never hold it.
		upstreamPassword := strings.TrimSpace(config.EnvVars[credentials.VictoriaMetricsAuthPasswordKey])
		if err := credentials.ValidateVictoriaMetricsAuth(upstreamPassword); err != nil {
			return nil, err
		}
		vars["vmauth_upstream_auth_username"] = credentials.VictoriaMetricsAuthUsername
		vars["vmauth_upstream_auth_password"] = upstreamPassword
		if publicKey := firstNonEmpty(
			config.EnvVars["VMAUTH_EDGE_JWT_PUBLIC_KEY_PEM_B64"],
			config.EnvVars["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"],
		); strings.TrimSpace(publicKey) != "" {
			vars["vmauth_edge_jwt_public_key_pem_b64"] = strings.TrimSpace(publicKey)
		}
	case "vmalert":
		ruleFiles, err := vmalertRuleFiles(repografana.Rules)
		if err != nil {
			return nil, err
		}
		vars["vmalert_rule_files"] = ruleFiles
		if datasource := strings.TrimRight(strings.TrimSpace(config.EnvVars["VMALERT_DATASOURCE_URL"]), "/"); datasource != "" {
			vars["vmalert_datasource_url"] = datasource
		}
		if notifiers := splitURLList(config.EnvVars["VMALERT_NOTIFIER_URL"]); len(notifiers) > 0 {
			vars["vmalert_notifier_urls"] = notifiers
		}
		datasourcePassword := strings.TrimSpace(config.EnvVars[credentials.VictoriaMetricsAuthPasswordKey])
		if err := credentials.ValidateVictoriaMetricsAuth(datasourcePassword); err != nil {
			return nil, err
		}
		vars["vmalert_datasource_auth_username"] = credentials.VictoriaMetricsAuthUsername
		vars["vmalert_datasource_auth_password"] = datasourcePassword
		notifierPassword := strings.TrimSpace(config.EnvVars[credentials.AlertmanagerAuthPasswordKey])
		if isMissingSecret(notifierPassword) {
			return nil, fmt.Errorf("%s is required for vmalert to notify Alertmanager; generate it with `frameworks cluster secrets generate-metrics-auth --out <file>` and import it into the SOPS-managed shared env", credentials.AlertmanagerAuthPasswordKey)
		}
		vars["vmalert_notifier_auth_username"] = credentials.AlertmanagerAuthUsername
		vars["vmalert_notifier_auth_password"] = notifierPassword
	case "alertmanager":
		externalNotificationsEnabled := true
		if raw := strings.TrimSpace(config.EnvVars["ALERTMANAGER_EXTERNAL_NOTIFICATIONS_ENABLED"]); raw != "" {
			parsed, parseErr := strconv.ParseBool(raw)
			if parseErr != nil {
				return nil, fmt.Errorf("ALERTMANAGER_EXTERNAL_NOTIFICATIONS_ENABLED must be a boolean: %w", parseErr)
			}
			externalNotificationsEnabled = parsed
		}
		vars["alertmanager_external_notifications_enabled"] = externalNotificationsEnabled
		hash := strings.TrimSpace(config.EnvVars[credentials.AlertmanagerAuthPasswordHashKey])
		if _, err := bcrypt.Cost([]byte(hash)); err != nil {
			return nil, fmt.Errorf("%s must be a bcrypt hash: %w", credentials.AlertmanagerAuthPasswordHashKey, err)
		}
		vars["alertmanager_auth_username"] = credentials.AlertmanagerAuthUsername
		vars["alertmanager_auth_password_bcrypt"] = hash
		// The critical-alert email fallback sends through the platform's
		// shared SMTP settings, the same mailbox pkg/email uses.
		for envKey, varName := range map[string]string{
			"ALERTMANAGER_LOOKOUT_URL":   "alertmanager_lookout_url",
			"LOOKOUT_ALERTMANAGER_TOKEN": "alertmanager_lookout_token",
			"ALERTMANAGER_HEARTBEAT_URL": "alertmanager_heartbeat_url",
			"ALERTMANAGER_EMAIL_TO":      "alertmanager_email_to",
			"FROM_EMAIL":                 "alertmanager_smtp_from",
			"SMTP_USER":                  "alertmanager_smtp_auth_username",
			"SMTP_PASSWORD":              "alertmanager_smtp_auth_password",
		} {
			if value := strings.TrimSpace(config.EnvVars[envKey]); value != "" {
				vars[varName] = value
			}
		}
		host := strings.TrimSpace(config.EnvVars["SMTP_HOST"])
		port := strings.TrimSpace(config.EnvVars["SMTP_PORT"])
		if host != "" && port != "" {
			vars["alertmanager_smtp_smarthost"] = net.JoinHostPort(host, port)
		}
	}

	if port := config.Port; port > 0 {
		switch component {
		case "prometheus":
			vars["prometheus_port"] = port
		case "victoriametrics":
			vars["victoriametrics_port"] = port
		case "vmagent":
			vars["vmagent_port"] = port
		case "vmauth":
			vars["vmauth_port"] = port
		case "vmalert":
			vars["vmalert_port"] = port
		case "alertmanager":
			vars["alertmanager_port"] = port
		}
	}
	return vars, nil
}

// vmalertRuleFiles returns the embedded rule files as base64-encoded entries
// sorted by name. Encoding keeps Prometheus templates opaque while Ansible
// evaluates role variables. The role writes exactly this set.
func vmalertRuleFiles(rules fs.FS) ([]map[string]any, error) {
	entries, err := fs.ReadDir(rules, "rules")
	if err != nil {
		return nil, fmt.Errorf("vmalert: read embedded rules: %w", err)
	}
	files := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yml") {
			continue
		}
		content, err := fs.ReadFile(rules, "rules/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("vmalert: read embedded rule file %s: %w", entry.Name(), err)
		}
		files = append(files, map[string]any{
			"name":        entry.Name(),
			"content_b64": base64.StdEncoding.EncodeToString(content),
		})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("vmalert: no embedded rule files")
	}
	// fs.ReadDir returns entries sorted by filename, so rule files render in a
	// stable order.
	return files, nil
}

func splitURLList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimRight(strings.TrimSpace(part), "/"); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// isMissingSecret reports an absent or template-placeholder secret value.
func isMissingSecret(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || value == "change-me"
}

// vmagentScrapeTargetPasswordKeys names, per scraped service, the env key of
// the password its scrape presents: VictoriaMetrics and Alertmanager require
// basic auth on every listener, loopback included.
var vmagentScrapeTargetPasswordKeys = map[string]struct {
	username, passwordKey string
}{
	"victoriametrics": {credentials.VictoriaMetricsAuthUsername, "VMAGENT_SCRAPE_VICTORIAMETRICS_PASSWORD"},
	"alertmanager":    {credentials.AlertmanagerAuthUsername, "VMAGENT_SCRAPE_ALERTMANAGER_PASSWORD"},
}

// vmagentScrapeTargetsWithAuth returns the scrape targets with basic auth
// added to each target of a service that requires it, and refuses a target
// whose password the env lacks.
func vmagentScrapeTargetsWithAuth(targets any, env map[string]string) (any, error) {
	list, ok := targets.([]map[string]any)
	if !ok {
		return targets, nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, target := range list {
		service := ""
		switch labels := target["labels"].(type) {
		case map[string]string:
			service = labels["frameworks_service"]
		case map[string]any:
			if name, isString := labels["frameworks_service"].(string); isString {
				service = name
			}
		}
		auth, ok := vmagentScrapeTargetPasswordKeys[service]
		if !ok {
			out = append(out, target)
			continue
		}
		password := strings.TrimSpace(env[auth.passwordKey])
		if isMissingSecret(password) {
			return nil, fmt.Errorf("vmagent scrapes %s on this host but has no password for it (%s); generate the metrics credentials with `frameworks cluster secrets generate-metrics-auth --out <file>` and import them into the SOPS-managed shared env", service, auth.passwordKey)
		}
		withAuth := make(map[string]any, len(target)+1)
		for k, v := range target {
			withAuth[k] = v
		}
		withAuth["basic_auth"] = map[string]any{"username": auth.username, "password": password}
		out = append(out, withAuth)
	}
	return out, nil
}

func vmauthUpstreamURL(env map[string]string) string {
	if env == nil {
		return ""
	}
	if upstream := strings.TrimSpace(env["VMAUTH_UPSTREAM_URL"]); upstream != "" {
		return strings.TrimRight(upstream, "/")
	}
	upstream := strings.TrimSpace(env["VMAUTH_UPSTREAM_WRITE_URL"])
	upstream = strings.TrimSuffix(upstream, "/")
	upstream = strings.TrimSuffix(upstream, "/api/v1/write")
	return strings.TrimSuffix(upstream, "/")
}

func prometheusStackRoleDetect(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (*detect.ServiceState, error) {
	if host.ExternalIP == "127.0.0.1" || host.ExternalIP == "localhost" {
		return &detect.ServiceState{Exists: false, Running: false}, nil
	}
	runner, err := helpers.SSHPool.Get(&ssh.ConnectionConfig{
		Address: host.ExternalIP, Port: 22, User: host.User, HostName: host.Name, Timeout: 10 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	if serviceName := prometheusStackSystemdServiceName(config); serviceName != "" {
		return detectSystemdUnit(ctx, runner, serviceName)
	}
	running, err := probeOutput(ctx, runner, "systemctl is-active prometheus victoriametrics vmagent vmauth vmalert alertmanager node_exporter 2>/dev/null | grep -qx active && echo RUNNING || echo NOT_RUNNING")
	if err != nil {
		return nil, fmt.Errorf("probe the prometheus stack units: %w", err)
	}
	active := strings.Contains(running, "RUNNING") && !strings.Contains(running, "NOT_RUNNING")
	return &detect.ServiceState{Exists: active, Running: active}, nil
}

func prometheusStackSystemdServiceName(config ServiceConfig) string {
	component := firstNonEmpty(metaString(config.Metadata, "component"), metaString(config.Metadata, "service_name"))
	switch component {
	case "prometheus", "victoriametrics", "vmagent", "vmauth", "vmalert", "alertmanager", "node_exporter":
		return component
	default:
		return ""
	}
}
