package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// nodeHostRole is one host-level role every planned host converges before its
// services: the node baseline (operator tools, log retention, sshd, fail2ban),
// then OS tuning. Provision and release apply converge them through
// convergeNodeHost, so both render the same role vars.
type nodeHostRole struct {
	name   string
	prov   provisioner.Provisioner
	config provisioner.ServiceConfig
}

// nodeHostProvisioners returns the node baseline and node tuning provisioners;
// tests replace it to converge without hosts.
var nodeHostProvisioners = func(pool *ssh.Pool) (baseline, tuning provisioner.Provisioner, err error) {
	baseline, err = provisioner.NewNodeBaselineProvisioner(pool)
	if err != nil {
		return nil, nil, fmt.Errorf("node baseline: %w", err)
	}
	tuning, err = provisioner.NewNodeTuningProvisioner(pool)
	if err != nil {
		return nil, nil, fmt.Errorf("node tuning: %w", err)
	}
	return baseline, tuning, nil
}

func nodeHostRoles(pool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, force bool) ([]nodeHostRole, error) {
	baseline, tuning, err := nodeHostProvisioners(pool)
	if err != nil {
		return nil, err
	}
	tuningMetadata := map[string]any{"profile": nodeTuningProfileForHost(manifest, host)}
	if ports := nodeReservedPorts(manifest, host); len(ports) > 0 {
		tuningMetadata["reserved_ports"] = ports
	}
	return []nodeHostRole{
		{name: "node baseline", prov: baseline, config: provisioner.ServiceConfig{Mode: "native", Metadata: map[string]any{}, Force: force}},
		{name: "node tuning", prov: tuning, config: provisioner.ServiceConfig{Mode: "native", Metadata: tuningMetadata, Force: force}},
	}, nil
}

// nodeReservedPorts returns the fixed listener ports of host that sit inside
// the kernel's default ephemeral range and so must be kept from automatic
// source-port assignment: the WireGuard port of a mesh member. Every other
// platform listener is below 32768.
func nodeReservedPorts(manifest *inventory.Manifest, host inventory.Host) []int {
	if manifest == nil {
		return nil
	}
	if port, ok := manifest.WireguardListenPort(host.Name); ok {
		return []int{port}
	}
	return nil
}

// convergeNodeHost applies each node host role whose check-mode precheck
// reports a change (every role with force). With dryRun it reports to out what
// would change and applies nothing. The roles restart no platform service:
// only sshd reloads, and journald restarts, when their config changed.
func convergeNodeHost(ctx context.Context, out io.Writer, pool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, force, dryRun bool) error {
	_, err := convergeNodeHostChanged(ctx, out, pool, manifest, host, force, dryRun)
	return err
}

// convergeNodeHostChanged is convergeNodeHost that also reports whether a role
// was applied to the host.
func convergeNodeHostChanged(ctx context.Context, out io.Writer, pool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, force, dryRun bool) (bool, error) {
	roles, err := nodeHostRoles(pool, manifest, host, force)
	if err != nil {
		return false, err
	}
	changed := false
	for _, role := range roles {
		if !force {
			inspection, checkErr := provisionInspectChanges(ctx, role.prov, host, role.config, nil)
			if checkErr != nil {
				return changed, fmt.Errorf("%s precheck: %w", role.name, checkErr)
			}
			if !inspection.Changed {
				ux.Success(out, fmt.Sprintf("    %s already converged", role.name))
				continue
			}
			if dryRun {
				fmt.Fprintf(out, "    [DRY-RUN] %s would converge\n", role.name)
				writeProvisionChangeTasks(out, "      ", inspection.Tasks)
				continue
			}
			fmt.Fprintf(out, "    converging %s\n", role.name)
			writeProvisionChangeTasks(out, "      ", inspection.Tasks)
		} else if dryRun {
			fmt.Fprintf(out, "    [DRY-RUN] %s would converge (forced)\n", role.name)
			continue
		}
		changed = true
		if err := runProvisionWatchedPhase(ctx, provisionApplyStallWindow, role.name, func(phaseCtx context.Context) error {
			return role.prov.Provision(phaseCtx, host, role.config)
		}); err != nil {
			return changed, fmt.Errorf("%s: %w", role.name, err)
		}
	}
	return changed, nil
}

// verifyFreshSSHLogin opens a new SSH session to each host, all at once,
// proving sshd still accepts the operator's key after the baseline reloaded it.
func verifyFreshSSHLogin(ctx context.Context, pool *ssh.Pool, manifest *inventory.Manifest, hosts []string) error {
	configs := make([]*ssh.ConnectionConfig, len(hosts))
	for i, name := range hosts {
		host, ok := manifest.GetHost(name)
		if !ok {
			return fmt.Errorf("host %s not found in manifest", name)
		}
		configs[i] = sshConfigFor(host)
	}
	failures := make([]string, len(hosts))
	var wg sync.WaitGroup
	for i, name := range hosts {
		wg.Go(func() {
			// A cached session from before the reload would prove nothing; the
			// login below reports any connection problem.
			_ = pool.CloseHost(configs[i]) //nolint:errcheck // superseded by the login result
			result, err := pool.Run(ctx, configs[i], "true")
			switch {
			case err != nil:
				failures[i] = fmt.Sprintf("%s (%v)", name, err)
			case result.ExitCode != 0:
				failures[i] = fmt.Sprintf("%s (exit %d: %s)", name, result.ExitCode, strings.TrimSpace(result.Stderr))
			}
		})
	}
	wg.Wait()
	var failed []string
	for _, failure := range failures {
		if failure != "" {
			failed = append(failed, failure)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("new SSH logins failed after the node baseline converged: %s", strings.Join(failed, "; "))
	}
	return nil
}
