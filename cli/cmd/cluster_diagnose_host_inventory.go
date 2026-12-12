package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// hostInventoryVersion is the snapshot format written by --write and read by
// --diff.
const hostInventoryVersion = 1

type hostInventoryOptions struct {
	Since        string
	Hosts        []string
	Edges        []string
	EdgeManifest string
	Check        bool
	WritePath    string
	DiffPath     string
}

func newClusterDiagnoseHostInventoryCmd() *cobra.Command {
	opts := hostInventoryOptions{Since: "24 hours ago"}
	cmd := &cobra.Command{
		Use:   "host-inventory",
		Short: "Collect a read-only inventory of every host and edge, optionally checked and compared with an earlier snapshot",
		Long: `Collect a read-only inventory of every host in the cluster manifest and every
node in the edge manifest over SSH: processes, listening sockets, established
outbound connections, systemd units, recently changed persistence files and
executables in temporary directories, logins, sessions and sudo use, kernel
crash reports, MistServer streams, auto-pushes and the addresses Mist logged,
warning and error log lines grouped per unit, and a resource summary.

Collection only reads. Secrets never leave the host in the report: URLs are
reduced to scheme and host, query strings, credential-like arguments and long
tokens are redacted, and environment variables are not read.

--check evaluates the inventory against a fixed rule table (exec sources and
unexpected streams in Mist, tunnels and local-address redirects Mist logged,
suspicious processes, executables in temporary directories, changed
persistence files, listeners the manifest does not plan, crashes, failed
units, logins, sudo use and warning/error groups). Rules run after collection
and never remove data from it. A warning fails the command; info findings do not.

--write saves the snapshot as JSON; --diff <old.json> lists what is new since
that snapshot (processes, listeners, outbound peers, files and Mist streams).`,
		Example: `  frameworks cluster diagnose host-inventory --check
  frameworks cluster diagnose host-inventory --edge edge-eu-1 --since "6 hours ago" --check
  frameworks cluster diagnose host-inventory --write before.json
  frameworks cluster diagnose host-inventory --diff before.json --check
  frameworks cluster diagnose host-inventory --output json > inventory.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rc, err := resolveClusterManifestForOutput(cmd, output == "json")
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			allTargets := diagnoseHostTargets(cmd.ErrOrStderr(), rc, opts.EdgeManifest)
			targets, err := filterHostInventoryTargets(allTargets, opts.Hosts, opts.Edges)
			if err != nil {
				return err
			}
			var previous *hostInventoryReport
			if opts.DiffPath != "" {
				previous, err = readHostInventorySnapshot(opts.DiffPath)
				if err != nil {
					return err
				}
			}
			sshKey := stringFlag(cmd, "ssh-key").Value
			pool := ssh.NewPool(30*time.Second, sshKey)
			defer pool.Close()
			runnerFor := func(host inventory.Host) (ssh.Runner, error) { return getRunner(host, pool) }
			report := collectHostInventory(cmd.Context(), targets, opts.Since, runnerFor)
			addHostInventoryPlacements(cmd.Context(), &report, rc.Manifest, allTargets)
			return finishHostInventory(cmd.OutOrStdout(), cmd.ErrOrStderr(), rc.Manifest, report, previous, opts, output == "json")
		},
	}
	cmd.Flags().StringVar(&opts.Since, "since", opts.Since, "Window for logs, logins, sudo use, crashes and changed files (date or systemd time, such as \"24 hours ago\")")
	cmd.Flags().StringSliceVar(&opts.Hosts, "host", nil, "Collect only these cluster hosts (repeatable)")
	cmd.Flags().StringSliceVar(&opts.Edges, "edge", nil, "Collect only these edge nodes (repeatable)")
	cmd.Flags().StringVar(&opts.EdgeManifest, "edge-manifest", "", "Edge manifest whose nodes are also collected (default: edge.yaml beside the cluster manifest)")
	cmd.Flags().BoolVar(&opts.Check, "check", false, "Evaluate the inventory against the security and health rules")
	cmd.Flags().StringVar(&opts.WritePath, "write", "", "Write the snapshot as JSON to this file")
	cmd.Flags().StringVar(&opts.DiffPath, "diff", "", "Compare with a snapshot written earlier by --write")
	return cmd
}

func addHostInventoryPlacements(ctx context.Context, report *hostInventoryReport, manifest *inventory.Manifest, targets []diagnoseHost) {
	type placementGroup struct{ service, deploy, cell, instance string }
	groups := map[placementGroup][]string{}
	placements := map[string][]hostInventoryPlacement{}
	add := func(host, name string, g placementGroup) {
		groups[g] = append(groups[g], host)
		placements[host] = append(placements[host], hostInventoryPlacement{
			Name: name, Deploy: g.deploy, Service: g.service, Cell: g.cell, group: g.instance,
		})
	}
	plan, err := orchestrator.NewPlanner(manifest).Plan(ctx, orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		report.PlacementError = err.Error()
	} else {
		for _, task := range plan.AllTasks {
			var instance string
			if label, ok := task.Metadata["instance_label"].(string); ok {
				instance = label
			}
			switch task.Type {
			case "redis":
				if task.Metadata["redis_role"] == "sentinel" {
					instance += "/sentinel"
				}
			case "postgres":
				instance = task.Name
			case "yugabyte":
				if view, viewErr := manifest.SQLDeploymentForHost(task.Host); viewErr == nil {
					instance = view.DatabaseDeployment
				} else {
					instance = task.Host
				}
			}
			add(task.Host, task.Name, placementGroup{task.ServiceID, task.Type, task.ClusterID, instance})
		}
	}
	for _, target := range targets {
		if target.Edge {
			group := placementGroup{service: "edge", deploy: "edge", cell: target.Host.Cluster}
			if group.cell == "" {
				group.instance = target.Name
			}
			add(target.Name, target.Name, group)
		}
	}
	for i := range report.Hosts {
		host := &report.Hosts[i]
		host.Placements = placements[host.Name]
		for j := range host.Placements {
			p := &host.Placements[j]
			for _, peer := range sortedUnique(groups[placementGroup{p.Service, p.Deploy, p.Cell, p.group}]) {
				if peer != host.Name {
					p.Peers = append(p.Peers, peer)
				}
			}
		}
		sort.Slice(host.Placements, func(i, j int) bool { return host.Placements[i].Name < host.Placements[j].Name })
	}
}

// filterHostInventoryTargets keeps the named hosts and edges; with neither
// filter every target is kept. An unknown name is an error so a typo does not
// pass as a clean host.
func filterHostInventoryTargets(targets []diagnoseHost, hosts, edges []string) ([]diagnoseHost, error) {
	if len(hosts) == 0 && len(edges) == 0 {
		return targets, nil
	}
	want := map[string]bool{}
	for _, name := range hosts {
		want["host:"+strings.TrimSpace(name)] = true
	}
	for _, name := range edges {
		want["edge:"+strings.TrimSpace(name)] = true
	}
	var out []diagnoseHost
	for _, target := range targets {
		key := "host:" + target.Name
		if target.Edge {
			key = "edge:" + target.Name
		}
		if want[key] {
			out = append(out, target)
			delete(want, key)
		}
	}
	if len(want) > 0 {
		missing := make([]string, 0, len(want))
		for key := range want {
			kind, name, _ := strings.Cut(key, ":")
			missing = append(missing, fmt.Sprintf("%s %q", kind, name))
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("not in the manifests: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// hostInventoryParallelism bounds how many hosts are probed at once; the
// probe reads the whole journal window, so it is also run at nice 19.
const hostInventoryParallelism = 6

// hostInventoryProbeTimeout bounds one host's probe.
const hostInventoryProbeTimeout = 4 * time.Minute

// collectHostInventory probes every target and returns the report in target
// order. A host that cannot be read keeps its entry with Error set.
func collectHostInventory(ctx context.Context, targets []diagnoseHost, since string, runnerFor func(inventory.Host) (ssh.Runner, error)) hostInventoryReport {
	report := hostInventoryReport{
		Version:     hostInventoryVersion,
		CollectedAt: time.Now().UTC().Format(time.RFC3339),
		Since:       since,
		Hosts:       make([]hostInventory, len(targets)),
	}
	script := hostInventoryProbe(since)
	sem := make(chan struct{}, hostInventoryParallelism)
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			inv := hostInventory{Name: target.Name, Address: target.Host.ExternalIP, Edge: target.Edge, EdgeMode: target.EdgeMode}
			runner, err := runnerFor(target.Host)
			if err != nil {
				inv.Error = "connect: " + err.Error()
				report.Hosts[i] = inv
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, hostInventoryProbeTimeout)
			defer cancel()
			result, err := runner.Run(probeCtx, hostInventoryRunCommand(script))
			if err != nil || result == nil {
				inv.Error = "probe failed: " + diagnosticCommandError(result, err)
				report.Hosts[i] = inv
				return
			}
			parsed := parseHostInventoryProbe(result.Stdout)
			parsed.Name, parsed.Address, parsed.Edge, parsed.EdgeMode = inv.Name, inv.Address, inv.Edge, inv.EdgeMode
			report.Hosts[i] = parsed
		}()
	}
	wg.Wait()
	return report
}

// finishHostInventory writes and compares the snapshot, evaluates the rules
// when asked, renders the report and returns an error when a host could not
// be read or a rule warned.
func finishHostInventory(stdout, stderr io.Writer, manifest *inventory.Manifest, report hostInventoryReport, previous *hostInventoryReport, opts hostInventoryOptions, jsonMode bool) error {
	if opts.WritePath != "" {
		if err := writeHostInventorySnapshot(opts.WritePath, report); err != nil {
			return err
		}
	}
	if previous != nil {
		diff := diffHostInventory(*previous, report)
		report.Diff = &diff
	}
	if opts.Check {
		report.Checks = evaluateHostInventory(report.Hosts, hostInventoryRuleEnvs(manifest, report.Hosts))
	}
	if jsonMode {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			return err
		}
	} else {
		renderHostInventory(stdout, report)
		if opts.WritePath != "" {
			fmt.Fprintf(stdout, "\nSnapshot written to %s\n", opts.WritePath)
		}
	}
	unreadable, warnings := 0, 0
	for _, host := range report.Hosts {
		if host.Error != "" {
			unreadable++
			if !jsonMode {
				ux.Fail(stderr, fmt.Sprintf("%s: %s", host.Name, host.Error))
			}
		}
	}
	for _, check := range report.Checks {
		if check.Level == hostRuleWarn {
			warnings++
		}
	}
	switch {
	case unreadable > 0 && warnings > 0:
		return fmt.Errorf("host-inventory could not read %d host(s) and its checks found %d warning(s)", unreadable, warnings)
	case unreadable > 0:
		return fmt.Errorf("host-inventory could not read %d host(s)", unreadable)
	case warnings > 0:
		return fmt.Errorf("host-inventory checks found %d warning(s)", warnings)
	}
	return nil
}

func writeHostInventorySnapshot(path string, report hostInventoryReport) error {
	report.Checks, report.Diff = nil, nil
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

func readHostInventorySnapshot(path string) (*hostInventoryReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	var report hostInventoryReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("parse snapshot %s: %w", path, err)
	}
	if report.Version != hostInventoryVersion {
		return nil, fmt.Errorf("snapshot %s has format version %d; this CLI reads version %d", path, report.Version, hostInventoryVersion)
	}
	return &report, nil
}

// renderHostInventory prints the inventory per host, then the diff and the
// checks. Long lists are cut to their first entries; --output json has all.
func renderHostInventory(w io.Writer, report hostInventoryReport) {
	fmt.Fprintf(w, "Host inventory (since %s, collected %s)\n", report.Since, report.CollectedAt)
	if report.PlacementError != "" {
		ux.Warn(w, "Declared placements unavailable: "+report.PlacementError)
	}
	for _, host := range report.Hosts {
		fmt.Fprintf(w, "\nHost: %s\n", diagnoseHostLabel(diagnoseHost{Name: host.Name, Host: inventory.Host{ExternalIP: host.Address}, Edge: host.Edge}))
		if host.Platform != nil {
			fmt.Fprintln(w, "  Platform: "+host.Platform.description())
		}
		if host.EdgeMode != "" {
			fmt.Fprintln(w, "  Declared edge mode: "+host.EdgeMode)
		}
		var declared, containers []string
		for _, p := range host.Placements {
			declared = append(declared, fmt.Sprintf("%s type=%s cell=%s peers=%s", p.Name, p.Deploy, dashIfEmpty(p.Cell), dashIfEmpty(strings.Join(p.Peers, ","))))
		}
		for _, c := range host.Containers {
			containers = append(containers, fmt.Sprintf("%s %s %s %s", c.Name, c.State, c.Image, c.ImageID))
		}
		renderList(w, "Declared placements", declared)
		if host.ContainerStatus != "" {
			renderList(w, "Docker containers ("+host.ContainerStatus+")", containers)
		}
		if host.Error != "" {
			ux.Fail(w, "  "+host.Error)
			continue
		}
		if !host.Privileged {
			ux.Warn(w, "  collected without root: other users' process paths, socket owners and protected files may be missing")
		}
		renderHostInventoryHost(w, host)
	}
	if report.Diff != nil {
		renderHostInventoryDiff(w, *report.Diff)
	}
	if report.Checks != nil {
		renderHostInventoryChecks(w, report.Checks)
	}
}

const hostInventoryTextLimit = 15

func renderList(w io.Writer, heading string, lines []string) {
	fmt.Fprintf(w, "  %s: %d\n", heading, len(lines))
	for i, line := range lines {
		if i == hostInventoryTextLimit {
			fmt.Fprintf(w, "    ... %d more (see --output json)\n", len(lines)-i)
			break
		}
		fmt.Fprintln(w, "    "+line)
	}
}

func renderHostInventoryHost(w io.Writer, host hostInventory) {
	exes := map[string]int{}
	users := map[string]int{}
	userland := 0
	for _, p := range host.Processes {
		if p.KernelThread {
			continue
		}
		userland++
		users[p.User]++
		exes[p.User+" "+p.program()]++
	}
	fmt.Fprintf(w, "  Processes: %d (%d kernel threads); by user: %s\n", userland, len(host.Processes)-userland, countList(users))
	renderList(w, "Distinct programs (user program xcount)", countLines(exes))

	var listeners []string
	for _, l := range host.Listeners {
		listeners = append(listeners, l.key())
	}
	renderList(w, "Listening sockets", listeners)

	var peers []string
	for _, p := range host.Outbound {
		peers = append(peers, fmt.Sprintf("%s x%d", p.key(), p.Connections))
	}
	renderList(w, "Outbound peers (most connections first)", peers)
	if len(host.Inbound) > 0 {
		var inbound []string
		for _, in := range host.Inbound {
			inbound = append(inbound, fmt.Sprintf("%d x%d", in.Port, in.Connections))
		}
		fmt.Fprintf(w, "  Inbound established connections by local port: %s\n", strings.Join(inbound, ", "))
	}

	var units []string
	active := 0
	for _, u := range host.Units {
		if u.Active == "active" {
			active++
		}
		if u.Active == "failed" || u.Restarts > 0 {
			units = append(units, fmt.Sprintf("%s %s/%s restarts=%d %s", u.Name, u.Active, u.Sub, u.Restarts, u.sinceText()))
		}
	}
	fmt.Fprintf(w, "  Service units: %d (%d active)\n", len(host.Units), active)
	renderList(w, "Failed or restarted units", units)

	var persistence, tmpExec []string
	olderTmpExec := 0
	for _, f := range host.Files {
		line := fmt.Sprintf("%s owner=%s modified=%s size=%d sha256=%s", f.Path, f.Owner, f.ModifiedAt, f.Size, shortHash(f.SHA256))
		switch {
		case f.Kind == hostFilePersistence:
			persistence = append(persistence, line)
		case f.InWindow:
			tmpExec = append(tmpExec, line)
		default:
			olderTmpExec++
		}
	}
	renderList(w, "Persistence files changed in window", persistence)
	older := fmt.Sprintf("%d older", olderTmpExec)
	if host.TmpExecTruncated {
		older += ", listing cut at the file limit"
	}
	renderList(w, fmt.Sprintf("Executables in /tmp, /var/tmp, /dev/shm changed in window (%s, see --output json)", older), tmpExec)

	var logins, sessions, sudo []string
	for _, l := range host.Logins {
		logins = append(logins, fmt.Sprintf("%s from %s x%d (%s .. %s)", l.User, l.From, l.Count, l.First, l.Last))
	}
	for _, s := range host.Sessions {
		sessions = append(sessions, fmt.Sprintf("%s %s from %s", s.User, s.TTY, s.From))
	}
	for _, s := range host.Sudo {
		sudo = append(sudo, fmt.Sprintf("%s as %s: %s x%d (%s .. %s)", s.User, s.RunAs, s.Command, s.Count, s.First, s.Last))
	}
	renderList(w, "Logins in window", logins)
	renderList(w, "Current sessions", sessions)
	renderList(w, "Sudo use in window", sudo)

	if findings := host.Kernel.report().findings(); len(findings) > 0 {
		renderList(w, "Crashes in window", findings)
	} else {
		fmt.Fprintln(w, "  Crashes in window: none")
	}

	if host.Mist != nil {
		m := host.Mist
		fmt.Fprintf(w, "  MistServer config (%s)\n", m.ConfigSource)
		if m.ConfigError != "" {
			ux.Warn(w, "    "+m.ConfigError)
		}
		var streams []string
		for _, s := range m.Streams {
			streams = append(streams, s.describe())
		}
		renderList(w, "  Configured streams", streams)
		var pushes []string
		for _, p := range m.AutoPushes {
			pushes = append(pushes, fmt.Sprintf("%s -> %s://%s", p.Stream, p.TargetScheme, p.TargetHost))
		}
		renderList(w, "  Auto-pushes", pushes)
		renderList(w, "  Active streams", m.ActiveStreams)
		var targets []string
		for _, t := range m.LogTargets {
			targets = append(targets, fmt.Sprintf("%s %s x%d (%s .. %s)", t.Kind, t.describe(), t.Count, t.First, t.Last))
		}
		renderList(w, "  Addresses and commands in Mist logs", targets)
	}

	var groups []string
	for _, g := range host.Journal {
		groups = append(groups, fmt.Sprintf("%5d %s %s %s .. %s %s", g.Count, g.Unit, g.Level, g.First, g.Last, g.Message))
	}
	heading := "Warning/error log groups (most frequent first)"
	if host.JournalTruncated {
		heading += ", cut at the line limit"
	}
	renderList(w, heading, groups)

	fmt.Fprintln(w, "  Resources:")
	reportResourceSnapshot(w, host.Resources.snapshot())
}

func countLines(counts map[string]int) []string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s x%d", k, counts[k]))
	}
	return out
}

func shortHash(h string) string {
	if len(h) > 16 {
		return h[:16]
	}
	if h == "" {
		return "-"
	}
	return h
}

func renderHostInventoryDiff(w io.Writer, diff hostInventoryDiffReport) {
	fmt.Fprintf(w, "\nNew since the snapshot of %s\n", diff.PreviousCollectedAt)
	for _, host := range diff.Hosts {
		fmt.Fprintf(w, "\nHost: %s\n", host.Host)
		if host.NotInPrevious {
			fmt.Fprintln(w, "  not in the earlier snapshot")
			continue
		}
		if host.empty() {
			ux.Success(w, "  nothing new")
			continue
		}
		for _, section := range []struct {
			name  string
			lines []string
		}{
			{"Processes (user program)", host.NewProcesses},
			{"Listening sockets", host.NewListeners},
			{"Outbound peers", host.NewOutboundPeers},
			{"Files (path sha256)", host.NewFiles},
			{"Mist streams", host.NewMistStreams},
			{"Platform changes", host.PlatformChanges},
			{"Unit changes", host.UnitChanges},
			{"Container changes", host.ContainerChanges},
		} {
			if len(section.lines) > 0 {
				renderList(w, section.name, section.lines)
			}
		}
	}
}

func renderHostInventoryChecks(w io.Writer, checks []hostInventoryCheck) {
	fmt.Fprintln(w, "\nChecks")
	host := ""
	for _, check := range checks {
		if check.Host != host {
			host = check.Host
			fmt.Fprintf(w, "\nHost: %s\n", host)
		}
		text := fmt.Sprintf("  %s: %s", check.Rule, check.Summary)
		switch check.Level {
		case hostRuleWarn:
			ux.Warn(w, text)
		case hostRuleOK:
			ux.Success(w, text)
		default:
			fmt.Fprintln(w, "  [info]"+strings.TrimPrefix(text, " "))
		}
		for i, finding := range check.Findings {
			if i == hostInventoryTextLimit {
				fmt.Fprintf(w, "      ... %d more (see --output json)\n", len(check.Findings)-i)
				break
			}
			fmt.Fprintln(w, "      "+finding)
		}
	}
}

// sortedUnique returns the sorted distinct values.
func sortedUnique(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}
