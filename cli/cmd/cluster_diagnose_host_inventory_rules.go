package cmd

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"

	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// Rule levels. A warning fails the command; info is reported only.
const (
	hostRuleOK   = "ok"
	hostRuleInfo = "info"
	hostRuleWarn = "warn"
)

type hostInventoryCheck struct {
	Host     string   `json:"host"`
	Rule     string   `json:"rule"`
	Level    string   `json:"level"`
	Summary  string   `json:"summary"`
	Findings []string `json:"findings,omitempty"`
}

// hostRuleEnv is what a rule knows about a host besides its inventory: the
// TCP ports the manifest plans there.
type hostRuleEnv struct {
	PlannedTCP map[int]string
}

type hostInventoryRule struct {
	ID string
	// Evaluate returns the level, a one-line summary and the findings.
	Evaluate func(host hostInventory, env hostRuleEnv) (string, string, []string)
}

// mistTemplateStreams are the stream templates Helmsman writes into Mist.
// Foghorn sends them in the ConfigSeed (api_balancing/internal/control/server.go,
// the templates list: live, vod, dvr, processing, pull), and the sidecar's
// streamConfigsFromSeed (api_sidecar/internal/config/manager.go) writes each
// under its own name with source "balance:<foghorn>/source/by-node/<node>",
// except dvr and processing, whose source is the inert file inertMistSource.
// Every other stream Helmsman writes is a Foghorn managed stream, tagged
// fw:managed:foghorn and fw:stream:<id> (api_sidecar/internal/control/managed_streams.go);
// only those carry operator-declared sources such as ts-exec.
var mistTemplateStreams = map[string]struct{ scheme, target string }{
	"live":       {"balance", ""},
	"vod":        {"balance", ""},
	"pull":       {"balance", ""},
	"dvr":        {"file", mistInertSource},
	"processing": {"file", mistInertSource},
}

// mistInertSource is the sidecar's inertMistSource.
const mistInertSource = "/tmp/none"

// hostTunnelHosts are domains of public tunnel services; a Mist that logs one
// fetched from or was redirected to a tunnel.
var hostTunnelHosts = []string{"trycloudflare.com", "ngrok.io", "ngrok.app", "ngrok-free.app", "ngrok-free.dev", "ngrok.dev", "loca.lt", "serveo.net", "localhost.run"}

// hostSuspiciousProcess matches the program or command line of processes
// that are tunnels, reverse shells, miners or download-and-run pipelines.
var hostSuspiciousProcess = []struct {
	Name    string
	Pattern *regexp.Regexp
}{
	{"tunnel client", regexp.MustCompile(`(?i)(^|/|\s)(cloudflared|ngrok|chisel|frpc|frps|bore|gost)(\s|$)`)},
	{"miner", regexp.MustCompile(`(?i)(^|/|\s)(xmrig|xmr-stak|minerd|cpuminer|kdevtmpfsi|kinsing)(\s|$)`)},
	{"reverse shell", regexp.MustCompile(`/dev/(tcp|udp)/|\bnc(at)?\s+.*-[a-z]*e\s|\bncat\b|\bsocat\b|\bbash\s+-i\b|\bsh\s+-i\b`)},
	{"inline interpreter", regexp.MustCompile(`\b(python[0-9.]*|perl|ruby|php)\s+-[a-zA-Z]*[ce]\s`)},
	{"decode and run", regexp.MustCompile(`base64\s+(-d|--decode)`)},
	{"download and run", regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*(ba|da|z)?sh\b`)},
}

// hostTmpDirs are the world-writable directories whose executables and
// processes the rules flag.
var hostTmpDirs = []string{"/tmp/", "/var/tmp/", "/dev/shm/"}

func inTmpDir(p string) bool {
	for _, dir := range hostTmpDirs {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}

// mistSharedPage reports Mist's shared-memory pages and semaphores in
// /dev/shm, which are Mist's own state, not programs.
func mistSharedPage(p string) bool {
	return strings.HasPrefix(p, "/dev/shm/Mst") || strings.HasPrefix(p, "/dev/shm/sem.Mst")
}

func tunnelHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	for _, domain := range hostTunnelHosts {
		if h == domain || strings.HasSuffix(h, "."+domain) {
			return true
		}
	}
	return false
}

// localHost reports loopback, link-local (cloud metadata), unspecified and
// localhost names.
func localHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
}

func loopbackAddress(addr string) bool {
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// hostInventoryRules is the rule table --check applies to every host.
var hostInventoryRules = []hostInventoryRule{
	{ID: "mist-streams", Evaluate: ruleMistStreams},
	{ID: "mist-auto-push", Evaluate: ruleMistAutoPush},
	{ID: "mist-log-targets", Evaluate: ruleMistLogTargets},
	{ID: "suspicious-processes", Evaluate: ruleSuspiciousProcesses},
	{ID: "tmp-executables", Evaluate: ruleTmpExecutables},
	{ID: "persistence-changes", Evaluate: rulePersistenceChanges},
	{ID: "unexpected-listeners", Evaluate: ruleUnexpectedListeners},
	{ID: "crashes", Evaluate: ruleCrashes},
	{ID: "failed-units", Evaluate: ruleFailedUnits},
	{ID: "logins", Evaluate: ruleLogins},
	{ID: "sudo", Evaluate: ruleSudo},
	{ID: "log-errors", Evaluate: ruleLogErrors},
}

// evaluateHostInventory applies every rule to every readable host.
func evaluateHostInventory(hosts []hostInventory, envs map[string]hostRuleEnv) []hostInventoryCheck {
	checks := []hostInventoryCheck{}
	for _, host := range hosts {
		if host.Error != "" {
			continue
		}
		for _, rule := range hostInventoryRules {
			level, summary, findings := rule.Evaluate(host, envs[host.Name])
			checks = append(checks, hostInventoryCheck{Host: host.Name, Rule: rule.ID, Level: level, Summary: summary, Findings: findings})
		}
	}
	return checks
}

// hostInventoryRuleEnvs gives each host the TCP ports the manifest plans
// there (diagnose ports' placement), and each edge its bundle's listeners.
func hostInventoryRuleEnvs(manifest *inventory.Manifest, hosts []hostInventory) map[string]hostRuleEnv {
	planned := map[string]map[int]string{}
	if manifest != nil {
		planned = diagnosePlannedPorts(manifest, nil)
	}
	envs := map[string]hostRuleEnv{}
	for _, host := range hosts {
		ports := map[int]string{}
		for port, owner := range planned[host.Name] {
			ports[port] = owner
		}
		if host.Edge {
			vmagent := false
			for _, l := range host.Listeners {
				if l.Proto == "tcp" && l.Port == servicedefs.Services["vmagent"].DefaultPort {
					vmagent = true
				}
			}
			for _, l := range edgeBundleListeners(host.EdgeMode, vmagent) {
				if l.Proto == "tcp" {
					ports[l.Port] = l.Owner
				}
			}
		}
		envs[host.Name] = hostRuleEnv{PlannedTCP: ports}
	}
	return envs
}

func ruleMistStreams(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if host.Mist == nil {
		return hostRuleOK, "no MistServer on this host", nil
	}
	var findings []string
	if host.Mist.ConfigError != "" {
		findings = append(findings, host.Mist.ConfigError)
	}
	managed, templates := 0, 0
	for _, s := range host.Mist.Streams {
		if want, ok := mistTemplateStreams[s.Name]; ok {
			templates++
			if s.SourceScheme != want.scheme || (want.target != "" && s.SourceTarget != want.target) {
				findings = append(findings, fmt.Sprintf("template stream %s has source %s:%s; Helmsman writes %s:%s", s.Name, s.SourceScheme, s.SourceTarget, want.scheme, want.target))
			}
			continue
		}
		if s.Managed && s.StreamIDTag {
			managed++
			continue
		}
		reason := "not a Helmsman template and not a Foghorn managed stream"
		if s.Managed {
			reason = "carries the managed tag without a stream id tag"
		}
		if strings.HasSuffix(s.SourceScheme, "-exec") {
			reason += ", exec source " + s.SourceScheme + ":" + s.SourceTarget
		}
		findings = append(findings, fmt.Sprintf("stream %s (source %s): %s", s.Name, s.SourceScheme, reason))
	}
	summary := fmt.Sprintf("%s: %d template(s), %d Foghorn managed", plural(len(host.Mist.Streams), "stream"), templates, managed)
	if len(findings) > 0 {
		return hostRuleWarn, summary + "; unexpected entries", findings
	}
	return hostRuleOK, summary, nil
}

// ruleMistAutoPush flags any configured auto-push: Helmsman starts pushes at
// runtime (push_start) and never writes auto_push into the Mist config.
func ruleMistAutoPush(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if host.Mist == nil || len(host.Mist.AutoPushes) == 0 {
		return hostRuleOK, "no auto-pushes configured", nil
	}
	var findings []string
	for _, p := range host.Mist.AutoPushes {
		findings = append(findings, fmt.Sprintf("%s -> %s://%s", p.Stream, p.TargetScheme, p.TargetHost))
	}
	return hostRuleWarn, plural(len(findings), "auto-push") + " configured; Helmsman never configures auto-pushes", findings
}

func ruleMistLogTargets(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if host.Mist == nil {
		return hostRuleOK, "no MistServer on this host", nil
	}
	execPrograms := map[string]bool{}
	for _, s := range host.Mist.Streams {
		if s.Managed && s.StreamIDTag && strings.HasSuffix(s.SourceScheme, "-exec") {
			execPrograms[s.SourceScheme+":"+s.SourceTarget] = true
			execPrograms[s.SourceScheme+":<command>"] = true
		}
	}
	var warn, info []string
	for _, t := range host.Mist.LogTargets {
		line := fmt.Sprintf("%s %s x%d (%s .. %s)", t.Kind, t.describe(), t.Count, t.First, t.Last)
		switch {
		case t.Kind == "exec" && !execPrograms[t.describe()]:
			warn = append(warn, line+": exec source not declared by a managed stream")
		case t.Kind == "exec":
			info = append(info, line)
		case tunnelHost(t.Target):
			warn = append(warn, line+": tunnel service")
		case t.Kind == "redirect" && localHost(t.Target):
			warn = append(warn, line+": redirect to a local address")
		}
	}
	if len(warn) > 0 {
		return hostRuleWarn, fmt.Sprintf("%s in Mist logs", plural(len(warn), "exec, tunnel or local-redirect hit")), append(warn, info...)
	}
	if len(info) > 0 {
		return hostRuleInfo, "exec sources in Mist logs match managed streams", info
	}
	return hostRuleOK, "no exec, tunnel or local-address redirect in Mist logs", nil
}

func ruleSuspiciousProcesses(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	counts := map[string]int{}
	for _, p := range host.Processes {
		if p.KernelThread {
			continue
		}
		var reasons []string
		text := p.program() + " " + p.Cmdline
		for _, s := range hostSuspiciousProcess {
			if s.Pattern.MatchString(text) {
				reasons = append(reasons, s.Name)
			}
		}
		if inTmpDir(p.Exe) || strings.HasPrefix(p.Exe, "/memfd:") {
			reasons = append(reasons, "runs from "+p.Exe)
		} else if p.Exe == "" && inTmpDir(p.program()) {
			reasons = append(reasons, "started from a temporary directory")
		}
		if p.ExeDeleted && (inTmpDir(p.Exe) || strings.HasPrefix(p.Exe, "/memfd:")) {
			reasons = append(reasons, "executable deleted")
		}
		if len(reasons) > 0 {
			counts[fmt.Sprintf("%s %s (%s)", p.User, p.program(), strings.Join(reasons, ", "))]++
		}
	}
	if len(counts) == 0 {
		return hostRuleOK, "no tunnel, miner, reverse-shell, download-and-run or temporary-directory processes", nil
	}
	return hostRuleWarn, plural(len(counts), "suspicious process group"), countLines(counts)
}

func ruleTmpExecutables(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	var findings []string
	older := 0
	for _, f := range host.Files {
		if f.Kind != hostFileTmpExec || mistSharedPage(f.Path) {
			continue
		}
		if !f.InWindow {
			older++
			continue
		}
		findings = append(findings, fmt.Sprintf("%s owner=%s modified=%s sha256=%s", f.Path, f.Owner, f.ModifiedAt, shortHash(f.SHA256)))
	}
	if len(findings) > 0 {
		return hostRuleWarn, plural(len(findings), "executable") + " in temporary directories changed in the window", findings
	}
	return hostRuleOK, fmt.Sprintf("no executable in temporary directories changed in the window (%d older)", older), nil
}

func rulePersistenceChanges(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	var findings []string
	for _, f := range host.Files {
		if f.Kind == hostFilePersistence {
			findings = append(findings, fmt.Sprintf("%s owner=%s modified=%s sha256=%s", f.Path, f.Owner, f.ModifiedAt, shortHash(f.SHA256)))
		}
	}
	if len(findings) > 0 {
		return hostRuleWarn, plural(len(findings), "file") + " under cron, systemd, ssh, sudoers, profile or preload paths changed in the window", findings
	}
	return hostRuleOK, "no cron, systemd, ssh, sudoers, profile or preload file changed in the window", nil
}

// ruleUnexpectedListeners flags TCP listeners on a non-loopback address whose
// port the manifest does not place on the host. SSH (22) is always expected;
// loopback-only agents such as vmagent, the Caddy admin API and containerd
// are not flagged.
func ruleUnexpectedListeners(host hostInventory, env hostRuleEnv) (string, string, []string) {
	var findings []string
	for _, l := range host.Listeners {
		if l.Proto != "tcp" || loopbackAddress(l.Address) || l.Port == 22 {
			continue
		}
		if _, ok := env.PlannedTCP[l.Port]; ok {
			continue
		}
		findings = append(findings, l.key())
	}
	findings = sortedUnique(findings)
	if len(findings) > 0 {
		return hostRuleWarn, plural(len(findings), "TCP listener") + " the manifest does not place on this host", findings
	}
	return hostRuleOK, "every non-loopback TCP listener is planned by the manifest", nil
}

func ruleCrashes(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	k := host.Kernel
	var findings []string
	if len(k.CoreDumps) > 0 {
		findings = append(findings, "core dumps: "+countList(k.CoreDumps))
	}
	if len(k.KernelFaults) > 0 {
		findings = append(findings, "segfaults/protection faults: "+countList(k.KernelFaults))
	}
	if len(k.OOMKills) > 0 {
		findings = append(findings, "OOM kills: "+countList(k.OOMKills))
	}
	if len(findings) > 0 {
		return hostRuleWarn, "processes crashed in the window", findings
	}
	return hostRuleOK, "no core dumps, segfaults or OOM kills in the window", nil
}

func ruleFailedUnits(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	var findings []string
	for _, u := range host.Units {
		if u.Active == "failed" {
			findings = append(findings, fmt.Sprintf("%s failed %s", u.Name, u.sinceText()))
		}
	}
	for unit, results := range host.Kernel.UnitFailures {
		findings = append(findings, fmt.Sprintf("%s failed in the window (%s)", unit, countList(results)))
	}
	for unit, n := range host.Kernel.UnitRestarts {
		findings = append(findings, fmt.Sprintf("%s restarted automatically %d time(s) in the window", unit, n))
	}
	sort.Strings(findings)
	if len(findings) > 0 {
		return hostRuleWarn, plural(len(findings), "unit finding"), findings
	}
	return hostRuleOK, "no failed or automatically restarted units", nil
}

// ruleLogins and ruleSudo report rather than warn: operators log in and use
// sudo, and this command's own sudo shows up as an sh run as root.
func ruleLogins(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if len(host.Logins) == 0 {
		return hostRuleOK, "no logins in the window", nil
	}
	var findings []string
	for _, l := range host.Logins {
		findings = append(findings, fmt.Sprintf("%s from %s x%d (%s .. %s)", l.User, l.From, l.Count, l.First, l.Last))
	}
	return hostRuleInfo, plural(len(host.Logins), "login source") + " in the window", findings
}

func ruleSudo(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if len(host.Sudo) == 0 {
		return hostRuleOK, "no sudo use in the window", nil
	}
	var findings []string
	for _, s := range host.Sudo {
		findings = append(findings, fmt.Sprintf("%s as %s: %s x%d (%s .. %s)", s.User, s.RunAs, s.Command, s.Count, s.First, s.Last))
	}
	return hostRuleInfo, plural(len(host.Sudo), "sudo command group") + " in the window", findings
}

// hostLogErrorTop is how many warning/error groups the log-errors rule lists.
const hostLogErrorTop = 10

func ruleLogErrors(host hostInventory, _ hostRuleEnv) (string, string, []string) {
	if len(host.Journal) == 0 {
		return hostRuleOK, "no warning or error log lines in the window", nil
	}
	var findings []string
	total := 0
	for i, g := range host.Journal {
		total += g.Count
		if i < hostLogErrorTop {
			findings = append(findings, fmt.Sprintf("%5d %s %s %s .. %s %s", g.Count, g.Unit, g.Level, g.First, g.Last, g.Message))
		}
	}
	return hostRuleInfo, fmt.Sprintf("%d warning/error line(s) in %s; top %d", total, plural(len(host.Journal), "group"), min(len(host.Journal), hostLogErrorTop)), findings
}
