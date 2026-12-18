package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/watchdog"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

// osUpdateHostAddress mirrors provisioner.hostAddressFor (unexported there).
// Inlined here to avoid widening the provisioner package's public surface
// for a single fleet-level command.
func osUpdateHostAddress(h inventory.Host) string {
	if h.ExternalIP != "" {
		return h.ExternalIP
	}
	return h.Name
}

// osUpdateCollectionsPath mirrors provisioner.ansibleCollectionsPath.
func osUpdateCollectionsPath(ansibleRoot, cacheCollectionsPath string) string {
	localCollectionsPath := filepath.Join(ansibleRoot, "collections")
	if cacheCollectionsPath == "" || cacheCollectionsPath == localCollectionsPath {
		return localCollectionsPath
	}
	return localCollectionsPath + string(os.PathListSeparator) + cacheCollectionsPath
}

// newClusterOSCmd is the parent for OS-level fleet operations (currently
// just `update`, with --check / --refresh / --apply gating mutation).
func newClusterOSCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "os",
		Short: "OS-level fleet operations (updates, tuning verification)",
		Long: `Operator-driven OS maintenance.

Production nodes do not install OS updates in the background; the
node_tuning role disables unattended-upgrades and the apt-daily timers.
Use these subcommands to apply updates on a maintenance window.`,
	}
	cmd.AddCommand(newClusterOSUpdateCmd())
	return cmd
}

// newClusterOSUpdateCmd handles both --check inventory and the
// mutating apply path. Flags:
//
//	--check    Inventory of pending updates across the fleet.
//	--refresh  Refresh apt lists during --check (only mutation in check mode).
//	--apply    Run the mutating upgrade playbook (default when --check is off).
//	--hosts    Comma-separated host names to limit the run.
//	--no-reboot Skip the reboot step even if /var/run/reboot-required exists.
func newClusterOSUpdateCmd() *cobra.Command {
	var (
		check         bool
		refresh       bool
		apply         bool
		hostsCSV      string
		noReboot      bool
		mode          string
		jsonMode      bool
		serial        int
		continueOnErr bool
		packages      []string
		edges         []string
	)

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Inspect or apply pending OS updates across the fleet",
		Long: `Check mode (default) reports the cached package transaction on Debian-family
and Arch hosts. --package also simulates installing a named package. On Arch it
shows both the package-only check and the full system transaction. --refresh
refreshes Debian package indexes only.

Apply mode (--apply): runs the mutating playbook on each host serially by
default, drains nothing (drain is operator responsibility for v1), upgrades
packages, try-restarts affected services, and reboots if required. Honors
--serial and --no-reboot.`,
		Example: `  frameworks cluster os update                    # check mode (default)
  frameworks cluster os update --refresh          # check + refresh apt lists
  frameworks cluster os update --hosts central-eu-1 --package chrony
  frameworks cluster os update --edge edge-us-1
  frameworks cluster os update --apply            # apply mutating upgrades
  frameworks cluster os update --apply --no-reboot
  frameworks cluster os update --hosts edge-fra-01,edge-fra-02`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !check && !apply {
				check = true
			}
			if check && apply {
				return fmt.Errorf("--check and --apply are mutually exclusive")
			}
			if apply && (len(packages) > 0 || len(edges) > 0) {
				return fmt.Errorf("--package and --edge are available in check mode only")
			}
			for _, name := range packages {
				if !osPackageName.MatchString(name) {
					return fmt.Errorf("invalid package name %q", name)
				}
			}
			if mode != "safe" && mode != "full" {
				return fmt.Errorf("--mode must be 'safe' or 'full', got %q", mode)
			}

			rc, err := resolveClusterManifestForOutput(cmd, check && (jsonMode || output == "json"))
			if err != nil {
				return err
			}
			defer rc.Cleanup()

			if check {
				return runOSUpdateCheck(cmd, rc, hostsCSV, edges, osUpdateCheckOptions{refresh, mode, packages}, jsonMode || output == "json")
			}
			return runOSUpdateApply(cmd, rc, hostsCSV, mode, noReboot, serial, continueOnErr)
		},
	}

	cmd.Flags().BoolVar(&check, "check", false, "Inventory of pending updates (default when --apply is absent)")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "In --check mode, refresh apt lists (the only mutation check mode performs)")
	cmd.Flags().BoolVar(&apply, "apply", false, "Run the mutating upgrade playbook")
	cmd.Flags().StringVar(&hostsCSV, "hosts", "", "Comma-separated cluster host names to limit the run")
	cmd.Flags().BoolVar(&noReboot, "no-reboot", false, "Skip reboot even if /var/run/reboot-required exists (apply only)")
	cmd.Flags().StringVar(&mode, "mode", "safe", "Debian upgrade mode: safe | full")
	cmd.Flags().StringSliceVar(&packages, "package", nil, "Simulate installing these packages (check only)")
	cmd.Flags().StringSliceVar(&edges, "edge", nil, "Inspect these nodes from the edge manifest (check only)")
	cmd.Flags().BoolVar(&jsonMode, "json", false, "Emit one JSON object per host in check mode")
	cmd.Flags().IntVar(&serial, "serial", 1, "How many hosts to process in parallel (apply only)")
	cmd.Flags().BoolVar(&continueOnErr, "continue-on-error", false, "Soft-fail per host instead of halting the fleet run (apply only)")

	return cmd
}

// The OS update runs are bounded by silence, not by their total duration, which grows with the fleet: every playbook
// output line and every Yugabyte node that finished its roll is progress. The apply window covers one silent apt
// upgrade and reboot of a host, and a Yugabyte node waiting for the masters to confirm it can go down and then for its
// own recovery, each up to the roll's recovery timeout.
const (
	osUpdateCheckStallWindow = 10 * time.Minute
	osUpdateApplyStallWindow = 60 * time.Minute
)

var osPackageName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9+_.-]*$`)

type osUpdateCheckOptions struct {
	refresh  bool
	mode     string
	packages []string
}

func runOSUpdateCheck(cmd *cobra.Command, rc *resolvedCluster, hostsCSV string, edges []string, opts osUpdateCheckOptions, jsonMode bool) (err error) {
	ctx, progress := watchdog.Start(cmd.Context(), "os update check", osUpdateCheckStallWindow)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()

	if !jsonMode {
		ux.Heading(cmd.OutOrStdout(), "Checking OS update state across fleet")
	}

	sshKey := stringFlag(cmd, "ssh-key").Value
	pool := fwssh.NewPool(30*time.Second, sshKey)
	defer pool.Close()

	var hosts []inventory.Host
	if len(edges) > 0 {
		targets, resolveErr := filterHostInventoryTargets(diagnoseHostTargets(cmd.ErrOrStderr(), rc, ""), splitCSVStrings(hostsCSV), edges)
		if resolveErr != nil {
			return resolveErr
		}
		for _, target := range targets {
			hosts = append(hosts, target.Host)
		}
	} else {
		hosts, err = osUpdateHostList(rc.Manifest, hostsCSV)
		if err != nil {
			return err
		}
	}
	if len(hosts) == 0 {
		return fmt.Errorf("no hosts resolved from manifest")
	}

	base := provisioner.NewBaseProvisioner("os-update-check", pool)
	results := make([]osUpdateCheckResult, len(hosts))
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, h := range hosts {
		i, h := i, h
		g.Go(func() error {
			results[i] = runOSUpdateHostCheck(gCtx, base, h, opts)
			progress.Report("checked OS packages on " + h.Name)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Host < results[j].Host })
	pending, incomplete := false, false
	for _, result := range results {
		pending = pending || result.Pending || result.RequestError != ""
		incomplete = incomplete || result.Error != ""
		if jsonMode {
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return err
			}
			continue
		}
		if result.Skipped {
			fmt.Fprintf(cmd.OutOrStdout(), "%s: package inspection unavailable (%s)\n", result.Host, result.Platform.description())
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %s [%s]", result.Host, result.UpgradeSummary, result.Platform.description())
		if result.IndexAgeSeconds != nil {
			fmt.Fprintf(cmd.OutOrStdout(), " (package index age=%ds)", *result.IndexAgeSeconds)
		}
		if len(result.NeedrestartUnits) > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "; units=%s", strings.Join(result.NeedrestartUnits, ","))
		}
		if result.RebootRequired {
			fmt.Fprintf(cmd.OutOrStdout(), "; reboot required")
			if len(result.RebootRequiredPkgs) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), " (%s)", strings.Join(result.RebootRequiredPkgs, ","))
			}
		}
		fmt.Fprintln(cmd.OutOrStdout())
		for i, p := range result.Packages {
			if i == 15 {
				fmt.Fprintf(cmd.OutOrStdout(), "  ... %d more (see --output json)\n", len(result.Packages)-i)
				break
			}
			fmt.Fprintf(cmd.OutOrStdout(), "  %s %s -> %s\n", p.Name, dashIfEmpty(p.Installed), p.Candidate)
		}
		if result.CLibraryChange != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "  C library %s: libc-collated database indexes on this host keep the old order until rebuilt; after upgrading, REINDEX every database frameworks cluster doctor names under Postgres collation versions, then ALTER DATABASE ... REFRESH COLLATION VERSION\n", result.CLibraryChange)
		}
		if result.RequestError != "" {
			fmt.Fprintln(cmd.OutOrStdout(), "  Package-only transaction: "+result.RequestError)
		} else if result.RequestSummary != "" {
			fmt.Fprintln(cmd.OutOrStdout(), "  Package-only transaction: "+result.RequestSummary)
		}
		if result.Error != "" {
			fmt.Fprintln(cmd.OutOrStdout(), "  Check failed: "+result.Error)
		}
	}
	if incomplete {
		return fmt.Errorf("one or more OS package checks failed")
	}
	if pending {
		return &ExitCodeError{Code: 2, Message: "OS updates pending"}
	}
	return nil
}

func runOSUpdateApply(cmd *cobra.Command, rc *resolvedCluster, hostsCSV, mode string, noReboot bool, serial int, continueOnErr bool) (err error) {
	ctx, progress := watchdog.Start(context.Background(), "os update apply", osUpdateApplyStallWindow)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()

	if mode != "safe" && mode != "full" {
		return fmt.Errorf("--mode must be 'safe' or 'full', got %q", mode)
	}
	if serial < 1 {
		serial = 1
	}

	ux.Heading(cmd.OutOrStdout(), "Applying OS updates across fleet")

	targets, err := osUpdateHostList(rc.Manifest, hostsCSV)
	if err != nil {
		return err
	}
	yugabyteNodes := map[string]bool{}
	for _, deployment := range rc.Manifest.SQLDeployments() {
		pg := deployment.Config
		if !pg.IsYugabyte() {
			continue
		}
		for _, node := range pg.Nodes {
			yugabyteNodes[node.Host] = true
		}
	}
	var others, yugabyteTargets []inventory.Host
	for _, host := range targets {
		if yugabyteNodes[host.Name] {
			yugabyteTargets = append(yugabyteTargets, host)
		} else {
			others = append(others, host)
		}
	}
	playbook := func(hosts []inventory.Host, serial int) error {
		names := make([]string, 0, len(hosts))
		for _, host := range hosts {
			names = append(names, host.Name)
		}
		return runOSUpdatePlaybook(ctx, cmd, rc, osUpdatePlaybookOpts{
			PlaybookFile: "playbooks/cluster_os_update.yml",
			HostsCSV:     strings.Join(names, ","),
			ExtraVars: map[string]any{
				"os_update_mode":          mode,
				"no_reboot":               noReboot,
				"os_update_serial":        serial,
				"os_update_halt_on_error": !continueOnErr,
			},
		})
	}
	if len(others) > 0 {
		if err := playbook(others, serial); err != nil {
			return err
		}
	}
	if len(yugabyteTargets) == 0 {
		return nil
	}
	// An OS update can restart or reboot a Yugabyte node, so Yugabyte nodes are updated one at a time through the roll,
	// whatever --serial says, and a failure stops the rest.
	sshPool := fwssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
	defer sshPool.Close()
	for _, deployment := range rc.Manifest.SQLDeployments() {
		if !deployment.Config.IsYugabyte() {
			continue
		}
		view, err := rc.Manifest.WithDatabaseDeployment(deployment.Name)
		if err != nil {
			return err
		}
		var cohort []inventory.Host
		for _, host := range yugabyteTargets {
			for _, node := range deployment.Config.Nodes {
				if host.Name == node.Host {
					cohort = append(cohort, host)
				}
			}
		}
		if len(cohort) == 0 {
			continue
		}
		roll := newYugabyteGate(cmd.OutOrStdout(), view, sshPool)
		names := make([]string, 0, len(cohort))
		for _, host := range cohort {
			roll.serving[host.Name] = roll.u.ServesYSQL(ctx, host)
			names = append(names, host.Name)
		}
		roll.setOrder(names)
		fmt.Fprintf(cmd.OutOrStdout(), "Updating %d Yugabyte node(s) one at a time\n", len(names))
		for _, name := range roll.order {
			for _, host := range cohort {
				if host.Name != name {
					continue
				}
				if err := roll.change(ctx, host, func(gate func() error) error {
					if gateErr := gate(); gateErr != nil {
						return gateErr
					}
					return playbook([]inventory.Host{host}, 1)
				}); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

type osUpdatePlaybookOpts struct {
	PlaybookFile string
	HostsCSV     string
	ExtraVars    map[string]any
}

// runOSUpdatePlaybook renders an inventory from the manifest and runs the
// named mutating playbook. Output streams through to the operator's terminal.
func runOSUpdatePlaybook(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, opts osUpdatePlaybookOpts) error {
	manifest := rc.Manifest
	root, err := provisioner.FindAnsibleRoot()
	if err != nil {
		return fmt.Errorf("locate ansible root: %w", err)
	}
	exec, err := ansiblerun.NewExecutor()
	if err != nil {
		return err
	}
	cache, err := (&ansiblerun.CollectionEnsurer{
		RequirementsFile: filepath.Join(root, "requirements.yml"),
	}).Ensure(ctx)
	if err != nil {
		return fmt.Errorf("ensure ansible collections + roles: %w", err)
	}

	sshKey := stringFlag(cmd, "ssh-key").Value
	hosts, err := osUpdateHostList(manifest, opts.HostsCSV)
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		return fmt.Errorf("no hosts resolved from manifest")
	}

	invHosts := make([]ansiblerun.Host, 0, len(hosts))
	hostNames := make([]string, 0, len(hosts))
	for _, h := range hosts {
		invHosts = append(invHosts, ansiblerun.Host{
			Name:       h.Name,
			Address:    osUpdateHostAddress(h),
			User:       h.User,
			PrivateKey: sshKey,
		})
		hostNames = append(hostNames, h.Name)
	}

	invDir, err := os.MkdirTemp("", "frameworks-os-update-*")
	if err != nil {
		return fmt.Errorf("mkdtemp: %w", err)
	}
	defer os.RemoveAll(invDir)

	renderer := &ansiblerun.InventoryRenderer{}
	invPath, err := renderer.Render(invDir, ansiblerun.Inventory{
		Hosts: invHosts,
		Groups: []ansiblerun.Group{{
			Name:  "os_update",
			Hosts: hostNames,
		}},
	})
	if err != nil {
		return fmt.Errorf("render inventory: %w", err)
	}

	envVars := map[string]string{
		"ANSIBLE_COLLECTIONS_PATH": osUpdateCollectionsPath(root, cache.CollectionsPath),
		"ANSIBLE_ROLES_PATH":       cache.RolesPath,
	}
	for _, k := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY", "HOME", "USER", "PATH"} {
		if v := os.Getenv(k); v != "" {
			envVars[k] = v
		}
	}

	return exec.Execute(ctx, ansiblerun.ExecuteOptions{
		Playbook:   filepath.Join(root, opts.PlaybookFile),
		Inventory:  invPath,
		ExtraVars:  opts.ExtraVars,
		PrivateKey: sshKey,
		Become:     true,
		WorkDir:    root,
		EnvVars:    envVars,
	})
}

// osUpdateHostList returns the manifest hosts that the OS-update command
// should target. When hostsCSV is empty, all manifest hosts are returned.
// Hosts in the manifest are presumed Debian-family; the playbook itself
// short-circuits with `meta: end_host` on non-Debian, so over-selection
// here is harmless.
func osUpdateHostList(manifest *inventory.Manifest, hostsCSV string) ([]inventory.Host, error) {
	if manifest == nil {
		return nil, nil
	}
	want := map[string]bool{}
	if hostsCSV != "" {
		for _, name := range splitCSVStrings(hostsCSV) {
			want[name] = true
		}
	}
	out := make([]inventory.Host, 0, len(manifest.Hosts))
	matched := make(map[string]bool, len(want))
	for _, h := range manifest.Hosts {
		// Filter against the immutable want set; mutating it mid-loop would
		// disable filtering for hosts visited after the last wanted match.
		if len(want) > 0 && !want[h.Name] {
			continue
		}
		out = append(out, h)
		matched[h.Name] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(want) > 0 {
		missing := make([]string, 0, len(want))
		for name := range want {
			if !matched[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("unknown host(s): %s", strings.Join(missing, ", "))
		}
	}
	return out, nil
}

type osUpdateCheckResult struct {
	Host               string            `json:"host"`
	Platform           fleetPlatform     `json:"platform"`
	ObservedAt         time.Time         `json:"observed_at"`
	Skipped            bool              `json:"skipped,omitempty"`
	AptListAgeSeconds  int64             `json:"apt_list_age_seconds"`
	IndexAgeSeconds    *int64            `json:"package_index_age_seconds,omitempty"`
	UpgradeSummary     string            `json:"upgrade_summary"`
	Packages           []osPackageChange `json:"packages"`
	RequestedPackages  []string          `json:"requested_packages,omitempty"`
	RequestSummary     string            `json:"package_only_summary,omitempty"`
	RequestError       string            `json:"package_only_error,omitempty"`
	Error              string            `json:"error,omitempty"`
	NeedrestartUnits   []string          `json:"needrestart_units"`
	RestartStatus      string            `json:"restart_status"`
	RebootRequired     bool              `json:"reboot_required"`
	RebootStatus       string            `json:"reboot_status"`
	RebootRequiredPkgs []string          `json:"reboot_required_pkgs"`
	CLibraryChange     string            `json:"c_library_change,omitempty"`
	Pending            bool              `json:"pending"`
}

type osPackageChange struct {
	Name      string `json:"name"`
	Installed string `json:"installed,omitempty"`
	Candidate string `json:"candidate"`
}

func runOSUpdateHostCheck(ctx context.Context, base *provisioner.BaseProvisioner, host inventory.Host, opts osUpdateCheckOptions) osUpdateCheckResult {
	result := osUpdateCheckResult{
		Host:              host.Name,
		ObservedAt:        time.Now().UTC(),
		AptListAgeSeconds: -1,
		UpgradeSummary:    "package transaction unavailable",
		Packages:          []osPackageChange{},
		RequestedPackages: opts.packages,
		RestartStatus:     "unknown",
		RebootStatus:      "unknown",
	}
	runner, err := base.GetRunner(host)
	if err != nil {
		result.Error = "connect: " + err.Error()
		return result
	}

	script := osUpdateCheckScript(opts)
	command := hostInventoryRunCommand(script)
	cmdResult, err := runner.Run(ctx, command)
	if cmdResult == nil || err != nil {
		result.Error = diagnosticCommandError(cmdResult, err)
		return result
	}
	return parseOSUpdateCheckOutput(cmdResult.Stdout, result)
}

// parseOSUpdateCheckOutput folds the FW_* key/value lines emitted by
// osUpdateCheckScript into the result and derives the Pending flag. It is pure:
// base carries the caller-initialized defaults (Host, AptListAgeSeconds=-1,
// the empty UpgradeSummary baseline).
func parseOSUpdateCheckOutput(stdout string, base osUpdateCheckResult) osUpdateCheckResult {
	result := base
	lines := strings.Split(stdout, "\n")
	result.Platform = parseFleetPlatform(lines)
	complete := false
	for _, line := range lines {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "FW_OS_CHECK_COMPLETE":
			complete = value == "true"
		case "FW_OS_FAMILY":
			if value == "skip" {
				result.Skipped = true
			}
		case "FW_APT_LIST_AGE_SECONDS":
			if age, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && age >= 0 {
				result.AptListAgeSeconds = age
				result.IndexAgeSeconds = &age
			}
		case "FW_INDEX_AGE_SECONDS":
			if age, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && age >= 0 {
				result.IndexAgeSeconds = &age
			}
		case "FW_UPGRADE_SUMMARY":
			result.UpgradeSummary = value
		case "FW_REQUEST_SUMMARY":
			result.RequestSummary = value
		case "FW_PLAN_ERROR":
			result.Error = strings.TrimSpace(result.Error + " " + value)
		case "FW_REQUEST_ERROR":
			result.RequestError = strings.TrimSpace(result.RequestError + " " + value)
		case "FW_PACKAGE":
			fields := strings.Split(value, "\t")
			if len(fields) == 3 {
				result.Packages = append(result.Packages, osPackageChange{Name: fields[0], Installed: fields[1], Candidate: fields[2]})
			}
		case "FW_RESTART_STATUS":
			result.RestartStatus = value
		case "FW_NEEDRESTART_UNIT":
			if value != "" {
				result.NeedrestartUnits = append(result.NeedrestartUnits, value)
			}
		case "FW_REBOOT_REQUIRED":
			result.RebootRequired = value == "true"
			result.RebootStatus = "no reboot marker"
			if result.RebootRequired {
				result.RebootStatus = "required"
			}
		case "FW_REBOOT_PKG":
			if value != "" {
				result.RebootRequiredPkgs = append(result.RebootRequiredPkgs, value)
			}
		}
	}
	if !complete && result.Error == "" {
		result.Error = "package check did not produce a complete result"
	}
	result.CLibraryChange = osCLibraryChange(result.Packages)
	result.Pending = len(result.Packages) > 0 ||
		(result.Platform.PackageManager == "apt" && result.Error == "" && !strings.HasPrefix(result.UpgradeSummary, "0 upgraded")) ||
		len(result.NeedrestartUnits) > 0 ||
		result.RebootRequired
	return result
}

// osCLibraryPackages are the packages that ship the GNU C library: Debian's libc6 and Arch's glibc.
var osCLibraryPackages = map[string]bool{"libc6": true, "glibc": true}

// osCLibraryChange reports a transaction that moves the GNU C library to another upstream version, as
// "2.43 -> 2.44". PostgreSQL versions libc collations by that upstream version (gnu_get_libc_version), so package
// releases within one upstream version do not count.
func osCLibraryChange(packages []osPackageChange) string {
	for _, p := range packages {
		name, _, _ := strings.Cut(p.Name, ":")
		if !osCLibraryPackages[name] || p.Installed == "" || p.Candidate == "(remove)" {
			continue
		}
		installed, candidate := osUpstreamVersion(p.Installed), osUpstreamVersion(p.Candidate)
		if installed != candidate {
			return installed + " -> " + candidate
		}
	}
	return ""
}

// osUpstreamVersion strips a package version's epoch, its distribution revision (Debian's after the last '-',
// Arch's pkgrel) and the build suffix after '+' or '~': 2.39-0ubuntu8.9, 1:2.39-1 and 2.39+r5+g856c426a7534-1 all
// give 2.39.
func osUpstreamVersion(version string) string {
	if _, rest, ok := strings.Cut(version, ":"); ok {
		version = rest
	}
	if i := strings.LastIndex(version, "-"); i > 0 {
		version = version[:i]
	}
	if i := strings.IndexAny(version, "+~"); i > 0 {
		version = version[:i]
	}
	return version
}

func osUpdateCheckScript(opts osUpdateCheckOptions) string {
	args := make([]string, 0, len(opts.packages))
	for _, name := range opts.packages {
		args = append(args, fwssh.ShellQuote(name))
	}
	return "export LC_ALL=C DEBIAN_FRONTEND=noninteractive\n" + fleetPlatformProbe +
		fmt.Sprintf("fw_refresh=%t\nfw_mode=%s\nset -- %s\n", opts.refresh, fwssh.ShellQuote(opts.mode), strings.Join(args, " ")) + osPackageTransactionProbe
}

const osPackageTransactionProbe = `
case "$fw_manager" in
  apt)
    if [ "$fw_refresh" = true ] && ! refreshed=$(apt-get update -qq 2>&1); then
      printf '%s\n' "$refreshed" | sed 's/^/FW_PLAN_ERROR=/'
      echo FW_OS_CHECK_COMPLETE=true
      exit 0
    fi
    if [ -e /var/lib/apt/periodic/update-success-stamp ]; then
      echo "FW_APT_LIST_AGE_SECONDS=$(($(date +%s) - $(stat -c %Y /var/lib/apt/periodic/update-success-stamp)))"
    fi
    if [ "$fw_mode" = full ]; then
      plan=$(apt-get --simulate --auto-remove dist-upgrade 2>&1)
    else
      plan=$(apt-get --simulate --auto-remove upgrade --with-new-pkgs 2>&1)
    fi
    if [ "$?" -eq 0 ] && printf '%s\n' "$plan" | grep -q '^[0-9][0-9]* upgraded'; then
      printf '%s\n' "$plan" | awk '
        /^[0-9]+ upgraded/ { print "FW_UPGRADE_SUMMARY="$0 }
        /^Inst / { current=""; field=3; if ($3 ~ /^\[/) { current=substr($3,2,length($3)-2); field=4 }
          print "FW_PACKAGE="$2 "\t" current "\t" substr($field,2) }
        /^Remv / { print "FW_PACKAGE="$2 "\t" substr($3,2,length($3)-2) "\t(remove)" }'
    else
      echo FW_PLAN_ERROR=APT transaction simulation did not return a package summary
      printf '%s\n' "$plan" | sed 's/^/FW_PLAN_ERROR=/'
    fi
    if [ "$#" -gt 0 ]; then
      if request=$(apt-get --simulate install -- "$@" 2>&1); then
        printf '%s\n' "$request" | sed -n 's/^\([0-9][0-9]* upgraded.*\)$/FW_REQUEST_SUMMARY=\1/p'
      else
        printf '%s\n' "$request" | sed 's/^/FW_REQUEST_ERROR=/'
      fi
    fi
    if command -v needrestart >/dev/null 2>&1 && restarts=$(needrestart -r l -b 2>/dev/null); then
      echo FW_RESTART_STATUS=observed
      printf '%s\n' "$restarts" | sed -n 's/^NEEDRESTART-SVC:[[:space:]]*/FW_NEEDRESTART_UNIT=/p'
    fi
    if [ -e /var/run/reboot-required ]; then
      echo FW_REBOOT_REQUIRED=true
      if [ -e /var/run/reboot-required.pkgs ]; then sed 's/^/FW_REBOOT_PKG=/' /var/run/reboot-required.pkgs; fi
    else
      echo FW_REBOOT_REQUIRED=false
    fi
    ;;
  pacman)
    dbpath=$(pacman-conf DBPath 2>/dev/null || true)
    oldest=
    for db in "${dbpath:-/var/lib/pacman}/sync/"*.db; do
      [ -e "$db" ] || continue
      stamp=$(stat -Lc %Y "$db" 2>/dev/null) || continue
      if [ -z "$oldest" ] || [ "$stamp" -lt "$oldest" ]; then oldest=$stamp; fi
    done
    if [ -n "$oldest" ]; then echo "FW_INDEX_AGE_SECONDS=$(($(date +%s) - oldest))"; fi
    if [ "$#" -gt 0 ]; then
      if request=$(pacman -Sp --needed --noconfirm --noprogressbar --print-format '%n %v' -- "$@" 2>&1); then
        printf '%s\n' "$request" | awk 'NF==2 && $1 ~ /^[a-zA-Z0-9][a-zA-Z0-9+_.-]*$/ { n++ } END { print "FW_REQUEST_SUMMARY=" n+0 " package changes" }'
      else
        printf '%s\n' "$request" | sed 's/^/FW_REQUEST_ERROR=/'
      fi
    fi
    if plan=$(pacman -Sup --needed --noconfirm --noprogressbar --print-format '%n %v' -- "$@" 2>&1); then
      if installed=$(pacman -Q 2>&1); then
        { printf '%s\n' "$installed" | sed 's/^/installed /'; printf '%s\n' "$plan"; } | awk '
          $1=="installed" { current[$2]=$3; next }
          NF==2 && $1 ~ /^[a-zA-Z0-9][a-zA-Z0-9+_.-]*$/ { print "FW_PACKAGE="$1 "\t" current[$1] "\t" $2; n++ }
          END { print "FW_UPGRADE_SUMMARY=" n+0 " package changes (cached Arch system transaction)" }'
      else
        printf '%s\n' "$installed" | sed 's/^/FW_PLAN_ERROR=/'
      fi
    else
      printf '%s\n' "$plan" | sed 's/^/FW_PLAN_ERROR=/'
    fi
    ;;
  *) echo FW_OS_FAMILY=skip ;;
esac
echo FW_OS_CHECK_COMPLETE=true
`
