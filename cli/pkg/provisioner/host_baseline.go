package provisioner

import (
	"context"
	"crypto/sha1" //nolint:gosec // matches the SHA-1 sums node_tuning_obsolete_preserve_modified records
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"frameworks/cli/internal/hostbaseline"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/inventory"
)

// Host policies of an edge host (EdgeProvisionConfig.HostPolicy, the edge
// role's edge_host_policy).
const (
	// HostPolicyManaged is a platform-managed host (edge manifest, platform
	// persona): the host baseline and the fleet OS policy apply without a
	// prompt.
	HostPolicyManaged = "managed"
	// HostPolicySelfhosted is an operator's own machine (`edge deploy`,
	// token-based `edge provision`, `edge tune`): the host baseline applies
	// after the operator confirms its plan, and the fleet OS policy never
	// runs.
	HostPolicySelfhosted = "selfhosted"
)

// Host baseline modes (EdgeProvisionConfig.HostBaseline, --host-baseline).
const (
	HostBaselineApply = "apply"
	HostBaselineCheck = "check"
)

// NormalizeHostPolicy validates a host policy; empty is selfhosted.
func NormalizeHostPolicy(policy string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", HostPolicySelfhosted:
		return HostPolicySelfhosted, nil
	case HostPolicyManaged:
		return HostPolicyManaged, nil
	default:
		return "", fmt.Errorf("invalid host policy %q (valid: managed, selfhosted)", policy)
	}
}

// NormalizeHostBaseline validates a --host-baseline value; empty is apply.
func NormalizeHostBaseline(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", HostBaselineApply:
		return HostBaselineApply, nil
	case HostBaselineCheck:
		return HostBaselineCheck, nil
	default:
		return "", fmt.Errorf("invalid --host-baseline %q (valid: apply, check)", mode)
	}
}

// HostBaselineKeyChange is one baseline sysctl whose running value differs.
type HostBaselineKeyChange struct {
	Key     string
	Current string
	Want    string
}

// HostBaselineFile is one baseline file and whether it differs on the host.
type HostBaselineFile struct {
	hostbaseline.File
	// State is "create", "update" or "unchanged".
	State string
}

// HostBaselineOverride is a sysctl.d file that sorts after the baseline's
// files and sets baseline keys, so its values win at boot.
type HostBaselineOverride struct {
	File string
	Keys []string
}

// HostBaselineBackup is an obsolete file an operator edited; applying keeps
// it as Path + ".frameworks-bak".
type HostBaselineBackup struct {
	Path    string
	Content string
}

// HostBaselinePlan is what applying the edge host baseline changes on one
// host.
type HostBaselinePlan struct {
	Files      []HostBaselineFile
	KeyChanges []HostBaselineKeyChange
	Obsolete   []string
	Backups    []HostBaselineBackup
	Overrides  []HostBaselineOverride
	// Restarts names the services applying restarts: systemd-resolved, when
	// it runs and its policy drop-in changes.
	Restarts []string
	// NoResolver is set when the host has no systemd-resolved, so the
	// resolver policy is a no-op.
	NoResolver bool
}

// Changes reports whether applying the plan changes anything on the host.
func (p HostBaselinePlan) Changes() bool {
	if len(p.KeyChanges) > 0 || len(p.Obsolete) > 0 {
		return true
	}
	for _, f := range p.Files {
		if f.State != "unchanged" {
			return true
		}
	}
	return false
}

// hostBaselineProbe is the read-only shell script whose output
// parseHostBaselineProbe reads. Lines: "K key<TAB>value" per baseline key the
// kernel exposes, "F path<TAB>sha256" per baseline file present, "O path"
// per obsolete file present, "C path<TAB>base64" per editable obsolete file,
// "X file<TAB>key" per key a later sysctl.d file sets, "R state" for
// systemd-resolved (active, inactive or absent).
func hostBaselineProbe(b hostbaseline.Baseline, files []hostbaseline.File) string {
	var s strings.Builder
	s.WriteString("set +e\n")
	for _, key := range slices.Sorted(maps.Keys(b.EdgeSysctls())) {
		p := "/proc/sys/" + strings.ReplaceAll(key, ".", "/")
		fmt.Fprintf(&s, "[ -r %s ] && printf 'K %s\\t%%s\\n' \"$(tr -s ' \\t' '  ' < %s)\"\n", shellQuote(p), key, shellQuote(p))
	}
	for _, f := range files {
		fmt.Fprintf(&s, "[ -f %s ] && printf 'F %s\\t%%s\\n' \"$(sha256sum < %s | cut -d' ' -f1)\"\n", shellQuote(f.Path), f.Path, shellQuote(f.Path))
	}
	for _, o := range b.ObsoleteFiles {
		dir, pattern := path.Dir(o), path.Base(o)
		fmt.Fprintf(&s, "for f in %s/%s; do [ -e \"$f\" ] && printf 'O %%s\\n' \"$f\"; done\n", shellQuote(dir), pattern)
	}
	for _, p := range slices.Sorted(maps.Keys(b.PreserveModified)) {
		fmt.Fprintf(&s, "[ -f %s ] && printf 'C %s\\t%%s\\n' \"$(base64 < %s | tr -d '\\n')\"\n", shellQuote(p), p, shellQuote(p))
	}
	skip := strings.Join(b.ObsoleteSysctlFiles(), " ")
	fmt.Fprintf(&s, `for dir in /etc/sysctl.d /run/sysctl.d /usr/local/lib/sysctl.d /usr/lib/sysctl.d /lib/sysctl.d; do
  [ -d "$dir" ] || continue
  for file in "$dir"/*.conf; do
    [ -f "$file" ] || continue
    name=${file##*/}
    case " %s " in *" $file "*) continue ;; esac
    [ "$name" = 91-frameworks-edge.conf ] && continue
    LC_ALL=C awk -v n="$name" 'BEGIN { exit !(n > "90-frameworks-baseline.conf") }' || continue
    sed -n 's/^[[:space:]]*-\{0,1\}\([A-Za-z0-9_./-]*\)[[:space:]]*=.*/\1/p' "$file" | while read -r key; do printf 'X %%s\t%%s\n' "$file" "$key"; done
  done
done
[ -f /etc/sysctl.conf ] && sed -n 's/^[[:space:]]*-\{0,1\}\([A-Za-z0-9_./-]*\)[[:space:]]*=.*/\1/p' /etc/sysctl.conf | while read -r key; do printf 'X /etc/sysctl.conf\t%%s\n' "$key"; done
if systemctl cat systemd-resolved.service >/dev/null 2>&1; then
  if systemctl is-active --quiet systemd-resolved.service; then echo 'R active'; else echo 'R inactive'; fi
else
  echo 'R absent'
fi
exit 0
`, skip)
	return s.String()
}

// parseHostBaselineProbe builds the plan from the probe output.
func parseHostBaselineProbe(b hostbaseline.Baseline, files []hostbaseline.File, out string) HostBaselinePlan {
	running := map[string]string{}
	present := map[string]string{}
	edited := map[string]string{}
	overrides := map[string][]string{}
	var overrideOrder []string
	resolver := "absent"
	var plan HostBaselinePlan
	want := b.EdgeSysctls()
	for line := range strings.SplitSeq(out, "\n") {
		tag, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		a, c, _ := strings.Cut(rest, "\t")
		switch tag {
		case "K":
			running[a] = strings.TrimSpace(c)
		case "F":
			present[a] = strings.TrimSpace(c)
		case "O":
			if !slices.Contains(plan.Obsolete, a) {
				plan.Obsolete = append(plan.Obsolete, a)
			}
		case "C":
			edited[a] = strings.TrimSpace(c)
		case "X":
			if _, baselineKey := want[c]; !baselineKey {
				continue
			}
			if _, seen := overrides[a]; !seen {
				overrideOrder = append(overrideOrder, a)
			}
			if !slices.Contains(overrides[a], c) {
				overrides[a] = append(overrides[a], c)
			}
		case "R":
			resolver = strings.TrimSpace(a)
		}
	}
	overridden := map[string]bool{}
	for _, file := range overrideOrder {
		plan.Overrides = append(plan.Overrides, HostBaselineOverride{File: file, Keys: overrides[file]})
		for _, k := range overrides[file] {
			overridden[k] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		current, exposed := running[key]
		if !exposed || overridden[key] || current == want[key] {
			continue
		}
		plan.KeyChanges = append(plan.KeyChanges, HostBaselineKeyChange{Key: key, Current: current, Want: want[key]})
	}
	resolverChanges := false
	for _, f := range files {
		state := "unchanged"
		sum := sha256.Sum256([]byte(f.Content))
		got, exists := present[f.Path]
		switch {
		case !exists:
			state = "create"
		case got != hex.EncodeToString(sum[:]):
			state = "update"
		}
		if f.Path == hostbaseline.ResolverFile {
			if resolver == "absent" {
				continue
			}
			resolverChanges = state != "unchanged"
		}
		plan.Files = append(plan.Files, HostBaselineFile{File: f, State: state})
	}
	plan.NoResolver = resolver == "absent"
	if resolverChanges && resolver == "active" {
		plan.Restarts = append(plan.Restarts, "systemd-resolved")
	}
	for _, p := range slices.Sorted(maps.Keys(edited)) {
		raw, err := base64.StdEncoding.DecodeString(edited[p])
		if err != nil {
			continue
		}
		sum := sha1.Sum(raw) //nolint:gosec // compared with recorded SHA-1 sums, not a security check
		if slices.Contains(b.PreserveModified[p], hex.EncodeToString(sum[:])) {
			continue
		}
		plan.Backups = append(plan.Backups, HostBaselineBackup{Path: p, Content: string(raw)})
	}
	return plan
}

// PlanHostBaseline reads what applying the edge host baseline would change on
// host, without changing anything. run executes a shell script on the host
// and returns its stdout.
func PlanHostBaseline(run func(script string) (string, error), b hostbaseline.Baseline, keepLocalDiscovery bool) (HostBaselinePlan, error) {
	files := b.EdgeFiles(keepLocalDiscovery)
	out, err := run(hostBaselineProbe(b, files))
	if err != nil {
		return HostBaselinePlan{}, fmt.Errorf("read the host baseline state: %w", err)
	}
	return parseHostBaselineProbe(b, files, out), nil
}

// PlanHostBaseline reads the host baseline plan of an edge host over the
// provisioner's runner (SSH, or the local shell for localhost).
func (e *EdgeProvisioner) PlanHostBaseline(ctx context.Context, host inventory.Host, keepLocalDiscovery bool) (HostBaselinePlan, error) {
	b, err := hostbaseline.Load()
	if err != nil {
		return HostBaselinePlan{}, err
	}
	return PlanHostBaseline(func(script string) (string, error) {
		res, runErr := e.RunCommand(ctx, host, script)
		if runErr != nil {
			return "", runErr
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return res.Stdout, nil
	}, b, keepLocalDiscovery)
}

// ApplyLocalHostBaseline applies the edge host baseline to this machine: the
// edge role's host baseline tasks (playbooks/edge_host_baseline.yml, tag
// host_baseline) over a local connection, as a self-hosted host, so the fleet
// OS policy does not run. The caller runs as root (`sudo frameworks edge tune
// --write`).
func ApplyLocalHostBaseline(ctx context.Context, keepLocalDiscovery bool) error {
	root, err := FindAnsibleRoot()
	if err != nil {
		return fmt.Errorf("host baseline: locate ansible root: %w", err)
	}
	executor, err := ansiblerun.NewExecutor()
	if err != nil {
		return fmt.Errorf("host baseline: %w", err)
	}
	cache, err := (&ansiblerun.CollectionEnsurer{RequirementsFile: filepath.Join(root, "requirements.yml")}).Ensure(ctx)
	if err != nil {
		return fmt.Errorf("host baseline: ensure ansible collections + roles: %w", err)
	}
	invDir, err := os.MkdirTemp("", "frameworks-host-baseline-*")
	if err != nil {
		return fmt.Errorf("host baseline: mkdtemp: %w", err)
	}
	defer os.RemoveAll(invDir)
	invPath, err := (&ansiblerun.InventoryRenderer{}).Render(invDir, ansiblerun.Inventory{
		Hosts: []ansiblerun.Host{{Name: "localhost", Address: "localhost", Connection: "local"}},
	})
	if err != nil {
		return fmt.Errorf("host baseline: render inventory: %w", err)
	}
	envVars := map[string]string{
		"ANSIBLE_COLLECTIONS_PATH": ansibleCollectionsPath(root, cache.CollectionsPath),
		"ANSIBLE_ROLES_PATH":       cache.RolesPath,
	}
	for _, k := range []string{"HOME", "USER", "PATH"} {
		if v := os.Getenv(k); v != "" {
			envVars[k] = v
		}
	}
	return executor.Execute(ctx, ansiblerun.ExecuteOptions{
		Playbook:  filepath.Join(root, "playbooks/edge_host_baseline.yml"),
		Inventory: invPath,
		ExtraVars: map[string]any{
			"edge_host_policy":          HostPolicySelfhosted,
			"edge_host_baseline":        HostBaselineApply,
			"edge_keep_local_discovery": keepLocalDiscovery,
			"edge_become":               false,
		},
		Tags:    []string{"host_baseline"},
		WorkDir: root,
		EnvVars: envVars,
	})
}

// prepareHostBaseline is provision step [2/7]. The edge role applies the host
// baseline; this step only decides what the operator sees first. A managed
// host applies it without a prompt. A self-hosted host is shown the plan and
// asked to confirm it before anything changes (ConfirmHostBaseline), unless
// --host-baseline=check leaves the host unchanged. macOS hosts have no host
// baseline: the container's edge-tuning oneshot sets the Docker VM's values.
func (e *EdgeProvisioner) prepareHostBaseline(ctx context.Context, host inventory.Host, config *EdgeProvisionConfig, remoteOS string) error {
	policy, err := NormalizeHostPolicy(config.HostPolicy)
	if err != nil {
		return err
	}
	mode, err := NormalizeHostBaseline(config.HostBaseline)
	if err != nil {
		return err
	}
	config.HostPolicy, config.HostBaseline = policy, mode
	if remoteOS != "linux" {
		fmt.Printf("[2/7] Host baseline: none on %s\n", remoteOS)
		return nil
	}
	if policy == HostPolicyManaged && mode == HostBaselineApply {
		fmt.Println("[2/7] Host baseline and fleet OS policy: applied by the edge role (managed host)")
		return nil
	}
	fmt.Printf("[2/7] Host baseline (%s host; the fleet OS policy does not run on self-hosted hosts)\n", policy)
	plan, err := e.PlanHostBaseline(ctx, host, config.KeepLocalDiscovery)
	if err != nil {
		return fmt.Errorf("host baseline: %w", err)
	}
	plan.Render(os.Stdout)
	switch {
	case mode == HostBaselineCheck:
		fmt.Println("  --host-baseline=check: the host is left unchanged; the doctor reports the drift")
		return nil
	case !plan.Changes() || config.DryRun || config.ConfirmHostBaseline == nil:
		return nil
	}
	return config.ConfirmHostBaseline(plan)
}

// Render writes the plan for an operator to confirm: every file with its
// exact content, each sysctl that changes from what to what, the obsolete
// files removed (an edited one is kept and shown), the services restarted,
// and any later sysctl.d file whose values still win over the baseline.
func (p HostBaselinePlan) Render(w io.Writer) {
	if !p.Changes() {
		fmt.Fprintln(w, "Host baseline: already applied; nothing changes.")
	} else {
		fmt.Fprintln(w, "Host baseline plan (applies without restarting MistServer, Caddy or Helmsman):")
	}
	for _, f := range p.Files {
		if f.State == "unchanged" {
			fmt.Fprintf(w, "  %s: unchanged\n", f.Path)
			continue
		}
		fmt.Fprintf(w, "  %s (%s):\n", f.Path, f.State)
		for line := range strings.SplitSeq(strings.TrimSuffix(f.Content, "\n"), "\n") {
			fmt.Fprintf(w, "    | %s\n", line)
		}
	}
	if len(p.KeyChanges) > 0 {
		fmt.Fprintln(w, "  Running sysctls set now:")
		for _, c := range p.KeyChanges {
			fmt.Fprintf(w, "    %s: %s -> %s\n", c.Key, c.Current, c.Want)
		}
	}
	if len(p.Obsolete) > 0 {
		fmt.Fprintln(w, "  Obsolete files of earlier FrameWorks releases removed:")
		for _, o := range p.Obsolete {
			fmt.Fprintf(w, "    %s\n", o)
		}
	}
	for _, b := range p.Backups {
		fmt.Fprintf(w, "  %s was edited; it is kept as %s.frameworks-bak (not loaded):\n", b.Path, b.Path)
		for line := range strings.SplitSeq(strings.TrimSuffix(b.Content, "\n"), "\n") {
			fmt.Fprintf(w, "    | %s\n", line)
		}
	}
	if len(p.Restarts) > 0 {
		fmt.Fprintf(w, "  Restarted: %s (turns off LLMNR and mDNS listeners)\n", strings.Join(p.Restarts, ", "))
	} else if p.NoResolver {
		fmt.Fprintln(w, "  No systemd-resolved on this host: the resolver policy does not apply.")
	}
	for _, o := range p.Overrides {
		fmt.Fprintf(w, "  Warning: %s sorts after the baseline and sets %s; its values win at boot.\n", o.File, strings.Join(o.Keys, ", "))
	}
}
