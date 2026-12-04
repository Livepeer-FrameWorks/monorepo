package provisioner

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

// RoleHealthURL returns the readiness URL the role's own validation waits on
// for the rendered role variables, as reached from the host itself, or "" when
// that validation does not probe HTTP.
type RoleHealthURL func(vars map[string]any) string

// ProbeHealth asks the readiness URL of the service once, from the host, the
// way the role's validate play does. It reports asked=false for a role with
// no HTTP readiness probe.
func (r *RolePlaybookProvisioner) ProbeHealth(ctx context.Context, host inventory.Host, config ServiceConfig) (bool, error) {
	if r.HealthURL == nil {
		return false, nil
	}
	vars, err := r.Builder(ctx, host, config, r.helpers())
	if err != nil {
		return false, fmt.Errorf("%s: build role vars: %w", r.RoleName, err)
	}
	url := r.HealthURL(vars)
	if url == "" {
		return false, nil
	}
	result, err := r.RunCommand(ctx, host, "curl -fsS -o /dev/null --max-time 5 "+ssh.ShellQuote(url))
	if err != nil {
		return true, fmt.Errorf("%s readiness probe %s: %w", r.GetName(), url, err)
	}
	if result.ExitCode != 0 {
		return true, fmt.Errorf("%s readiness probe %s: exit %d: %s", r.GetName(), url, result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return true, nil
}

// serviceHealthURL is the readiness URL of a generic service role: the one
// go_service validate.yml waits on in native mode, or compose_stack
// validate.yml in docker mode.
func serviceHealthURL(vars map[string]any) string {
	if _, native := vars["go_service_name"]; native {
		port, _ := vars["go_service_port"].(int) //nolint:errcheck // an absent port is zero: no probe
		if port <= 0 {
			return ""
		}
		host, _ := vars["go_service_health_host"].(string) //nolint:errcheck // absent means the role default
		if host == "" {
			host = "127.0.0.1"
		}
		path := ""
		switch {
		case stringVar(vars, "go_service_livepeer_expected_keystore_dir") != "":
			path = "/healthz"
		case stringVar(vars, "go_service_health_protocol") == "http":
			path = stringVar(vars, "go_service_health_path")
		}
		if path == "" {
			return ""
		}
		return "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + path
	}
	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		return ""
	}
	port, _ := service["port"].(int)           //nolint:errcheck // an absent port is zero: no probe
	path, _ := service["health_path"].(string) //nolint:errcheck // an absent path is empty: no probe
	if port <= 0 || path == "" {
		return ""
	}
	return "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + path
}

func stringVar(vars map[string]any, key string) string {
	value, _ := vars[key].(string) //nolint:errcheck // a missing or non-string variable reads as empty
	return value
}
