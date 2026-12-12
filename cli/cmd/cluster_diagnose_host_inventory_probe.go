package cmd

import (
	"encoding/json"
	"fmt"
	"net"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/pkg/ssh"
)

// hostInventoryReport is the collected inventory; --write saves it and
// --diff reads it back. Checks and Diff are only set for the run that asked
// for them and are not saved.
type hostInventoryReport struct {
	Version        int                      `json:"version"`
	CollectedAt    string                   `json:"collected_at"`
	Since          string                   `json:"since"`
	Hosts          []hostInventory          `json:"hosts"`
	PlacementError string                   `json:"placement_error,omitempty"`
	Checks         []hostInventoryCheck     `json:"checks,omitempty"`
	Diff           *hostInventoryDiffReport `json:"diff,omitempty"`
}

type hostInventory struct {
	Name             string                   `json:"name"`
	Address          string                   `json:"address"`
	Edge             bool                     `json:"edge"`
	EdgeMode         string                   `json:"edge_mode,omitempty"`
	Error            string                   `json:"error,omitempty"`
	Privileged       bool                     `json:"privileged"`
	CollectedAt      string                   `json:"collected_at,omitempty"`
	WindowStart      string                   `json:"window_start,omitempty"`
	EdgeContainer    bool                     `json:"edge_container,omitempty"`
	Processes        []hostInventoryProcess   `json:"processes"`
	Listeners        []hostInventorySocket    `json:"listeners"`
	Outbound         []hostInventoryPeer      `json:"outbound"`
	Inbound          []hostInventoryInbound   `json:"inbound"`
	Units            []hostInventoryUnit      `json:"units"`
	Files            []hostInventoryFile      `json:"files"`
	Logins           []hostInventoryLogin     `json:"logins"`
	Sessions         []hostInventorySession   `json:"sessions"`
	Sudo             []hostInventorySudo      `json:"sudo"`
	Kernel           hostInventoryKernel      `json:"kernel"`
	Mist             *hostInventoryMist       `json:"mist,omitempty"`
	Journal          []hostInventoryLogGroup  `json:"journal"`
	JournalTruncated bool                     `json:"journal_truncated,omitempty"`
	TmpExecTruncated bool                     `json:"tmp_exec_truncated,omitempty"`
	Resources        hostInventoryResources   `json:"resources"`
	Platform         *fleetPlatform           `json:"platform,omitempty"`
	Containers       []hostInventoryContainer `json:"containers,omitempty"`
	ContainerStatus  string                   `json:"container_status,omitempty"`
	Placements       []hostInventoryPlacement `json:"placements,omitempty"`
}

type hostInventoryContainer struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	ImageID string `json:"image_id"`
	State   string `json:"state"`
}

type hostInventoryPlacement struct {
	Name    string   `json:"name"`
	Deploy  string   `json:"deploy"`
	Service string   `json:"service"`
	Cell    string   `json:"cell,omitempty"`
	Peers   []string `json:"peer_hosts,omitempty"`
	group   string
}

type hostInventoryProcess struct {
	User         string  `json:"user"`
	PID          int     `json:"pid"`
	PPID         int     `json:"ppid"`
	Exe          string  `json:"exe,omitempty"`
	ExeDeleted   bool    `json:"exe_deleted,omitempty"`
	Cwd          string  `json:"cwd,omitempty"`
	Cmdline      string  `json:"cmdline"`
	StartedAt    string  `json:"started_at,omitempty"`
	CPUPercent   float64 `json:"cpu_percent"`
	MemPercent   float64 `json:"mem_percent"`
	KernelThread bool    `json:"kernel_thread,omitempty"`
}

// program is the executable path, or argv[0] when the path was not readable.
func (p hostInventoryProcess) program() string {
	if p.Exe != "" {
		return p.Exe
	}
	if fields := strings.Fields(p.Cmdline); len(fields) > 0 {
		return fields[0]
	}
	return "?"
}

type hostInventorySocket struct {
	Proto   string `json:"proto"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Process string `json:"process,omitempty"`
}

func (s hostInventorySocket) key() string {
	text := fmt.Sprintf("%s %s", s.Proto, net.JoinHostPort(s.Address, strconv.Itoa(s.Port)))
	if s.Process != "" {
		text += " " + s.Process
	}
	return text
}

type hostInventoryPeer struct {
	Remote      string `json:"remote"`
	Port        int    `json:"port"`
	Process     string `json:"process,omitempty"`
	Connections int    `json:"connections"`
}

func (p hostInventoryPeer) key() string {
	text := net.JoinHostPort(p.Remote, strconv.Itoa(p.Port))
	if p.Process != "" {
		text += " " + p.Process
	}
	return text
}

type hostInventoryInbound struct {
	Port        int `json:"port"`
	Connections int `json:"connections"`
}

type hostInventoryUnit struct {
	Name     string `json:"name"`
	Active   string `json:"active"`
	Sub      string `json:"sub"`
	Since    string `json:"since,omitempty"`
	Restarts int    `json:"restarts"`
	Fragment string `json:"fragment,omitempty"`
}

// sinceText renders when the unit entered its current state.
func (u hostInventoryUnit) sinceText() string {
	if u.Since == "" {
		return "(time unknown)"
	}
	return "since " + u.Since
}

const (
	hostFilePersistence = "persistence"
	hostFileTmpExec     = "tmp-exec"
)

type hostInventoryFile struct {
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	Owner      string `json:"owner"`
	ModifiedAt string `json:"modified_at"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256,omitempty"`
	// InWindow is true when the file changed after the --since window start.
	InWindow bool `json:"in_window"`
}

type hostInventoryLogin struct {
	User  string `json:"user"`
	From  string `json:"from"`
	Count int    `json:"count"`
	First string `json:"first"`
	Last  string `json:"last"`
}

type hostInventorySession struct {
	User string `json:"user"`
	TTY  string `json:"tty"`
	From string `json:"from,omitempty"`
}

type hostInventorySudo struct {
	User    string `json:"user"`
	RunAs   string `json:"run_as"`
	Command string `json:"command"`
	Count   int    `json:"count"`
	First   string `json:"first"`
	Last    string `json:"last"`
}

type hostInventoryKernel struct {
	UnitFailures map[string]map[string]int `json:"unit_failures"`
	UnitRestarts map[string]int            `json:"unit_restarts"`
	CoreDumps    map[string]int            `json:"core_dumps"`
	KernelFaults map[string]int            `json:"kernel_faults"`
	OOMKills     map[string]int            `json:"oom_kills"`
}

func (k hostInventoryKernel) report() hostCrashReport {
	return hostCrashReport{UnitFailures: k.UnitFailures, UnitRestarts: k.UnitRestarts, CoreDumps: k.CoreDumps, KernelFaults: k.KernelFaults, OOMKills: k.OOMKills}
}

type hostInventoryMist struct {
	// ConfigSource is "native" (/etc/mistserver.conf) or "container" (the
	// frameworks-edge container's /etc/frameworks/mistserver.conf).
	ConfigSource  string                    `json:"config_source"`
	ConfigError   string                    `json:"config_error,omitempty"`
	Streams       []hostInventoryMistStream `json:"streams"`
	AutoPushes    []hostInventoryMistPush   `json:"auto_pushes"`
	ActiveStreams []string                  `json:"active_streams"`
	LogTargets    []hostInventoryLogTarget  `json:"log_targets"`
}

type hostInventoryMistStream struct {
	Name         string `json:"name"`
	SourceScheme string `json:"source_scheme"`
	SourceTarget string `json:"source_target,omitempty"`
	Managed      bool   `json:"managed"`
	StreamIDTag  bool   `json:"stream_id_tag"`
	AlwaysOn     bool   `json:"always_on,omitempty"`
}

func (s hostInventoryMistStream) describe() string {
	text := s.Name + " source=" + s.SourceScheme
	if s.SourceTarget != "" {
		text += ":" + s.SourceTarget
	}
	if s.Managed {
		text += " managed"
		if !s.StreamIDTag {
			text += "(no stream id tag)"
		}
	}
	if s.AlwaysOn {
		text += " always-on"
	}
	return text
}

type hostInventoryMistPush struct {
	Stream       string `json:"stream"`
	TargetScheme string `json:"target_scheme"`
	TargetHost   string `json:"target_host,omitempty"`
}

// hostInventoryLogTarget is one address or command Mist logged: Kind is
// "redirect" for "Following redirect to", "url" for any other URL and "exec"
// for an -exec: source.
type hostInventoryLogTarget struct {
	Kind   string `json:"kind"`
	Scheme string `json:"scheme"`
	Target string `json:"target"`
	Count  int    `json:"count"`
	First  string `json:"first"`
	Last   string `json:"last"`
}

func (t hostInventoryLogTarget) describe() string {
	if t.Kind == "exec" {
		return t.Scheme + ":" + t.Target
	}
	return t.Scheme + "://" + t.Target
}

type hostInventoryLogGroup struct {
	Unit    string `json:"unit"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Count   int    `json:"count"`
	First   string `json:"first"`
	Last    string `json:"last"`
}

type hostInventoryFilesystem struct {
	Mount            string  `json:"mount"`
	TotalBytes       uint64  `json:"total_bytes"`
	UsedBytes        uint64  `json:"used_bytes"`
	AvailableBytes   uint64  `json:"available_bytes"`
	InodeUsedPercent float64 `json:"inode_used_percent,omitempty"`
}

type hostInventoryResources struct {
	CPUs              int                       `json:"cpus"`
	CPUSampled        bool                      `json:"cpu_sampled"`
	CPUBusyPercent    float64                   `json:"cpu_busy_percent"`
	IOWaitPercent     float64                   `json:"iowait_percent"`
	MemTotalBytes     uint64                    `json:"mem_total_bytes"`
	MemAvailableBytes uint64                    `json:"mem_available_bytes"`
	Load              [3]float64                `json:"load"`
	Filesystems       []hostInventoryFilesystem `json:"filesystems"`
	raw               resourceSnapshot
}

func newHostInventoryResources(snap resourceSnapshot) hostInventoryResources {
	r := hostInventoryResources{
		CPUs: snap.CPUs, CPUSampled: snap.CPUSampled, CPUBusyPercent: snap.CPUBusyPct, IOWaitPercent: snap.IOWaitPct,
		MemTotalBytes: snap.MemTotal, MemAvailableBytes: snap.MemAvail, Load: snap.Load, raw: snap,
	}
	for _, m := range snap.Mounts {
		fs := hostInventoryFilesystem{Mount: m.Mount, TotalBytes: m.Total, UsedBytes: m.Used, AvailableBytes: m.Available}
		if m.hasInodes && m.InodeTotal > 0 {
			fs.InodeUsedPercent = 100 * float64(m.InodesUsed) / float64(m.InodeTotal)
		}
		r.Filesystems = append(r.Filesystems, fs)
	}
	return r
}

// snapshot returns the resource probe result for the text report; a snapshot
// read back from JSON is rebuilt from the exported fields.
func (r hostInventoryResources) snapshot() resourceSnapshot {
	if r.raw.CPUs != 0 || len(r.raw.Mounts) != 0 || r.raw.MemTotal != 0 {
		return r.raw
	}
	snap := resourceSnapshot{CPUs: r.CPUs, CPUSampled: r.CPUSampled, CPUBusyPct: r.CPUBusyPercent, IOWaitPct: r.IOWaitPercent, MemTotal: r.MemTotalBytes, MemAvail: r.MemAvailableBytes, Load: r.Load, HasLoad: true}
	for _, fs := range r.Filesystems {
		snap.Mounts = append(snap.Mounts, resourceMount{Mount: fs.Mount, Total: fs.TotalBytes, Used: fs.UsedBytes, Available: fs.AvailableBytes, hasBlockSize: true})
	}
	return snap
}

// hostInventoryMarker opens the probe's output and appears in its own command
// line, which is how the probe's processes are told apart from the host's.
const hostInventoryMarker = "@@fw-host-inventory"

// Line limits keep one host's output bounded on a busy edge; a report cut at
// a limit says so.
const (
	hostInventoryJournalLines = 20000
	hostInventoryTmpFiles     = 2000
	hostInventorySudoLines    = 5000
	hostInventoryHashMaxBytes = 16 << 20
)

// hostInventoryLogPattern selects warning and error lines: journal priority
// warning or worse, JSON or logfmt level fields (Helmsman and the Go
// services), and MistServer's WARN/FAIL/ERROR/CRIT prefixes. In journal JSON a
// MESSAGE's own quotes are escaped, hence the optional backslashes.
const hostInventoryLogPattern = `"PRIORITY":"[0-4]"|level\\?"?[:=]\\?"?(warn|warning|error|fatal|panic)|(WARN|FAIL|ERROR|CRIT)[: ]`

// hostInventoryProbe reads the host and prints one @@section per fact. It
// changes nothing: every command lists, reads or hashes. Platform and Docker
// facts are collected on any host; the deeper probe uses Linux facilities. The window start is
// resolved on the host (GNU date, else systemd-analyze) so journal, find,
// last and docker all use the same instant.
func hostInventoryProbe(since string) string {
	persistence := strings.Join([]string{
		"/etc/cron.d", "/etc/cron.daily", "/etc/cron.hourly", "/etc/cron.weekly", "/etc/cron.monthly", "/etc/crontab",
		"/var/spool/cron", "/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system", "/etc/init.d",
		"/root/.ssh", "/home/*/.ssh", "/etc/ld.so.preload", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/rc.local",
		"/etc/profile", "/etc/profile.d", "/etc/bash.bashrc", "/root/.bashrc", "/root/.profile",
		"/etc/sudoers", "/etc/sudoers.d", "/etc/passwd", "/etc/group", "/etc/shadow", "/etc/ssh/sshd_config", "/etc/ssh/sshd_config.d",
	}, " ")
	return `set +e
echo "` + hostInventoryMarker + `"
echo "@@platform"
` + fleetPlatformProbe + `
echo "@@containers"
if command -v docker >/dev/null 2>&1 && ids=$(docker container ls -aq 2>/dev/null); then
  if [ -z "$ids" ]; then
    echo "status observed"
  elif rows=$(printf '%s\n' "$ids" | xargs -n 100 docker inspect --type container --format '{{.Name}} {{.Config.Image}} {{.Image}} {{.State.Status}}' 2>/dev/null); then
    echo "status observed"
    printf '%s\n' "$rows"
  else
    echo "status unavailable"
  fi
else
  echo "status unavailable"
fi
if [ "$(uname -s)" != Linux ]; then echo "@@unsupported $(uname -s)"; exit 0; fi
SINCE=` + ssh.ShellQuote(since) + `
SINCE_UNIX=$(date -d "$SINCE" +%s 2>/dev/null)
if [ -z "$SINCE_UNIX" ] && command -v systemd-analyze >/dev/null 2>&1; then
  SINCE_UNIX=$(systemd-analyze timestamp "$SINCE" 2>/dev/null | sed -n 's/.*UNIX seconds: @\([0-9]*\).*/\1/p')
fi
if [ -z "$SINCE_UNIX" ]; then echo "@@error cannot resolve --since on this host"; exit 0; fi
SINCE_ABS=$(date -d "@$SINCE_UNIX" '+%Y-%m-%d %H:%M:%S')
LOW="nice -n 19"
command -v ionice >/dev/null 2>&1 && LOW="$LOW ionice -c3"
EDGE_CONTAINER=""
if command -v docker >/dev/null 2>&1 && docker inspect frameworks-edge >/dev/null 2>&1; then EDGE_CONTAINER=frameworks-edge; fi
echo "@@meta"
echo "now $(date +%s)"
echo "since $SINCE_UNIX"
echo "uid $(id -u)"
echo "self $$"
echo "container $EDGE_CONTAINER"
echo "@@processes"
ps -eo user:64,pid,ppid,etimes,pcpu,pmem,args --no-headers 2>/dev/null
echo "@@process-paths"
for d in /proc/[0-9]*; do
  e=$(readlink "$d/exe" 2>/dev/null); c=$(readlink "$d/cwd" 2>/dev/null)
  [ -n "$e$c" ] && printf '%s\t%s\t%s\n' "${d#/proc/}" "$e" "$c"
done
echo "@@listeners"
if command -v ss >/dev/null 2>&1; then ss -Hltunp 2>/dev/null; else for t in tcp tcp6 udp udp6; do echo "` + procNetMarker + ` $t"; cat /proc/net/$t 2>/dev/null; done; fi
echo "@@established"
command -v ss >/dev/null 2>&1 && ss -Htnp state established 2>/dev/null
echo "@@units"
UNITS=$(systemctl list-units --type=service --all --no-legend --plain 2>/dev/null | awk '$1 ~ /\.service$/ {print $1}')
[ -n "$UNITS" ] && systemctl show -p Id,ActiveState,SubState,ActiveEnterTimestamp,StateChangeTimestamp,NRestarts,FragmentPath $UNITS 2>/dev/null
echo "@@files"
{
  find ` + persistence + ` -xdev \( -type f -o -type l \) -newermt "@$SINCE_UNIX" -printf 'persistence\t%u\t%T@\t%s\t%p\n' 2>/dev/null
  find /tmp /var/tmp /dev/shm -xdev -type f -perm /111 -printf 'tmp-exec\t%u\t%T@\t%s\t%p\n' 2>/dev/null | head -n ` + strconv.Itoa(hostInventoryTmpFiles) + `
} | while IFS="$(printf '\t')" read -r kind owner mtime size file; do
  sum=-
  if [ -f "$file" ] && [ "$size" -le ` + strconv.Itoa(hostInventoryHashMaxBytes) + ` ] 2>/dev/null; then sum=$(sha256sum "$file" 2>/dev/null | cut -c1-64); fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$kind" "$owner" "$mtime" "$size" "${sum:--}" "$file"
done
echo "@@logins"
last -w --time-format iso -s "$SINCE_ABS" 2>/dev/null
echo "@@who"
who 2>/dev/null
echo "@@sudo"
journalctl _COMM=sudo --since "@$SINCE_UNIX" --no-pager -o short-unix 2>/dev/null | grep -a 'COMMAND=' | head -n ` + strconv.Itoa(hostInventorySudoLines) + `
echo "@@crashes"
(
` + hostCrashProbe(since) + `
)
echo "@@resources"
(
` + resourceProbeScript + `
)
echo "@@journal"
$LOW journalctl --since "@$SINCE_UNIX" --no-pager -o json --output-fields=_SYSTEMD_UNIT,SYSLOG_IDENTIFIER,PRIORITY,MESSAGE 2>/dev/null | grep -aE '` + hostInventoryLogPattern + `' | head -n ` + strconv.Itoa(hostInventoryJournalLines) + `
echo "@@container-log"
[ -n "$EDGE_CONTAINER" ] && $LOW docker logs --timestamps --since "$SINCE_UNIX" frameworks-edge 2>&1 | grep -aE '` + hostInventoryLogPattern + `' | head -n ` + strconv.Itoa(hostInventoryJournalLines) + `
if [ -n "$EDGE_CONTAINER" ]; then
  echo "@@mist-config container"
  docker exec frameworks-edge cat /etc/frameworks/mistserver.conf 2>/dev/null
  echo "@@mist-active"
  docker exec frameworks-edge ls /dev/shm 2>/dev/null | sed -n 's/^MstSTATE//p'
elif [ -f /etc/mistserver.conf ]; then
  echo "@@mist-config native"
  cat /etc/mistserver.conf 2>/dev/null
  echo "@@mist-active"
  ls /dev/shm 2>/dev/null | sed -n 's/^MstSTATE//p'
fi
echo "@@mist-log-targets"
{
  if [ -n "$EDGE_CONTAINER" ]; then docker logs --timestamps --since "$SINCE_UNIX" frameworks-edge 2>&1
  else journalctl -u frameworks-mistserver --since "@$SINCE_UNIX" --no-pager -o short-unix 2>/dev/null; fi
} | $LOW awk '
function note(key) { if (!(key in c)) f[key] = $1; c[key]++; l[key] = $1 }
{
  s = $0
  while (match(s, /[A-Za-z][A-Za-z0-9+.-]*:\/\/[^\/ "?#<>]+/)) {
    k = "url"; if (substr(s, 1, RSTART - 1) ~ /redirect to $/) k = "redirect"
    note(k "\t" substr(s, RSTART, RLENGTH)); s = substr(s, RSTART + RLENGTH)
  }
  s = $0
  while (match(s, /[A-Za-z0-9]+-exec:[^ "]*/)) { note("exec\t" substr(s, RSTART, RLENGTH)); s = substr(s, RSTART + RLENGTH) }
}
END { for (k in c) print c[k] "\t" f[k] "\t" l[k] "\t" k }'
echo "@@end"
`
}

// hostInventoryRunCommand runs the probe as root when the login is not root
// and may use sudo without a password, so other users' processes, socket
// owners and protected files are visible; otherwise it runs as the login.
func hostInventoryRunCommand(script string) string {
	quoted := ssh.ShellQuote(script)
	return `if [ "$(id -u)" != 0 ] && sudo -n true 2>/dev/null; then sudo -n sh -c ` + quoted + `; else sh -c ` + quoted + `; fi`
}

// splitHostInventorySections splits probe output at its @@section lines. A
// section line is the whole line; its words after the name are kept as the
// section's argument.
func splitHostInventorySections(output string) (map[string][]string, map[string]string) {
	sections := map[string][]string{}
	args := map[string]string{}
	current := ""
	known := map[string]bool{
		"@@unsupported": true, "@@error": true, "@@meta": true, "@@platform": true, "@@containers": true, "@@processes": true, "@@process-paths": true,
		"@@listeners": true, "@@established": true, "@@units": true, "@@files": true, "@@logins": true,
		"@@who": true, "@@sudo": true, "@@crashes": true, "@@resources": true, "@@journal": true,
		"@@container-log": true, "@@mist-config": true, "@@mist-active": true, "@@mist-log-targets": true, "@@end": true,
	}
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if strings.HasPrefix(trimmed, "@@") {
			name, arg, _ := strings.Cut(trimmed, " ")
			if known[name] {
				current = name
				args[name] = strings.TrimSpace(arg)
				if _, ok := sections[name]; !ok {
					sections[name] = []string{}
				}
				continue
			}
		}
		if current != "" {
			sections[current] = append(sections[current], trimmed)
		}
	}
	return sections, args
}

func parseHostInventoryProbe(output string) hostInventory {
	var inv hostInventory
	if !strings.Contains(output, hostInventoryMarker) {
		inv.Error = "probe printed no inventory"
		return inv
	}
	sections, args := splitHostInventorySections(output)
	if p := parseFleetPlatform(sections["@@platform"]); p.OS != "" {
		inv.Platform = &p
	}
	for _, line := range sections["@@containers"] {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "status" {
			inv.ContainerStatus = fields[1]
		} else if len(fields) == 4 && strings.HasPrefix(fields[0], "/") && strings.HasPrefix(fields[2], "sha256:") {
			inv.Containers = append(inv.Containers, hostInventoryContainer{strings.TrimPrefix(fields[0], "/"), fields[1], fields[2], fields[3]})
		}
	}
	if kernel, ok := args["@@unsupported"]; ok {
		inv.Error = fmt.Sprintf("host inventory reads Linux hosts only (this host runs %s)", kernel)
		return inv
	}
	if msg, ok := args["@@error"]; ok {
		inv.Error = msg
		return inv
	}
	if _, ok := sections["@@end"]; !ok {
		inv.Error = "probe output incomplete"
	}
	meta := map[string]string{}
	for _, line := range sections["@@meta"] {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		meta[key] = strings.TrimSpace(value)
	}
	now := unixTime(meta["now"])
	inv.CollectedAt = formatTime(now)
	windowStart := unixTime(meta["since"])
	inv.WindowStart = formatTime(windowStart)
	inv.Privileged = meta["uid"] == "0"
	inv.EdgeContainer = meta["container"] != ""
	self := int(int64Or(meta["self"]))

	inv.Processes = parseInventoryProcesses(sections["@@processes"], sections["@@process-paths"], now, self)
	inv.Listeners = parseInventoryListeners(strings.Join(sections["@@listeners"], "\n"))
	inv.Outbound, inv.Inbound = parseInventoryEstablished(sections["@@established"], inv.Listeners)
	inv.Units = parseInventoryUnits(sections["@@units"])
	inv.Files = parseInventoryFiles(sections["@@files"], windowStart)
	tmpExec := 0
	for _, f := range inv.Files {
		if f.Kind == hostFileTmpExec {
			tmpExec++
		}
	}
	inv.TmpExecTruncated = tmpExec >= hostInventoryTmpFiles
	inv.Logins = parseInventoryLogins(sections["@@logins"])
	inv.Sessions = parseInventorySessions(sections["@@who"])
	inv.Sudo = parseInventorySudo(sections["@@sudo"])
	crash := parseHostCrashProbe(strings.Join(sections["@@crashes"], "\n"))
	inv.Kernel = hostInventoryKernel{UnitFailures: crash.UnitFailures, UnitRestarts: crash.UnitRestarts, CoreDumps: crash.CoreDumps, KernelFaults: crash.KernelFaults, OOMKills: crash.OOMKills}
	inv.Resources = newHostInventoryResources(parseResourceProbe(strings.Join(sections["@@resources"], "\n")))
	journal := sections["@@journal"]
	container := sections["@@container-log"]
	inv.JournalTruncated = len(journal) >= hostInventoryJournalLines || len(container) >= hostInventoryJournalLines
	inv.Journal = groupInventoryLogs(journal, container)
	if source, ok := args["@@mist-config"]; ok {
		inv.Mist = parseInventoryMist(source, strings.Join(sections["@@mist-config"], "\n"), sections["@@mist-active"], sections["@@mist-log-targets"])
	} else if targets := parseInventoryLogTargets(sections["@@mist-log-targets"]); len(targets) > 0 {
		inv.Mist = &hostInventoryMist{ConfigSource: "none", ConfigError: "no MistServer config on this host", Streams: []hostInventoryMistStream{}, AutoPushes: []hostInventoryMistPush{}, ActiveStreams: []string{}, LogTargets: targets}
	}
	return inv
}

func unixTime(value string) time.Time {
	sec, frac, _ := strings.Cut(strings.TrimSpace(value), ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil || s <= 0 {
		return time.Time{}
	}
	var nanos int64
	if frac != "" {
		frac = (frac + "000000000")[:9]
		nanos = int64Or(frac)
	}
	return time.Unix(s, nanos).UTC()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// logTime reads the leading timestamp of a log line: unix seconds from
// journalctl -o short-unix or RFC3339 from docker logs --timestamps.
func logTime(value string) string {
	if t := unixTime(value); !t.IsZero() {
		return formatTime(t)
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return formatTime(t)
	}
	return ""
}

// hostInventoryCmdlineLimit is how much of a sanitized command line is kept.
const hostInventoryCmdlineLimit = 240

func parseInventoryProcesses(psLines, pathLines []string, now time.Time, self int) []hostInventoryProcess {
	type paths struct{ exe, cwd string }
	byPID := map[int]paths{}
	for _, line := range pathLines {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		pid, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		byPID[pid] = paths{exe: parts[1], cwd: parts[2]}
	}
	out := []hostInventoryProcess{}
	for _, line := range psLines {
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[1])
		ppid, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		args := strings.Join(fields[6:], " ")
		// The probe's own shells carry the marker in their command line;
		// commands it runs are its direct children.
		if pid == self || (self != 0 && ppid == self) || strings.Contains(args, hostInventoryMarker) {
			continue
		}
		p := hostInventoryProcess{User: fields[0], PID: pid, PPID: ppid, Cmdline: truncateRunes(redactSecrets(args), hostInventoryCmdlineLimit)}
		p.KernelThread = pid == 2 || ppid == 2
		if elapsed, err := strconv.ParseInt(fields[3], 10, 64); err == nil && !now.IsZero() {
			p.StartedAt = formatTime(now.Add(-time.Duration(elapsed) * time.Second))
		}
		p.CPUPercent, p.MemPercent = floatOr(fields[4]), floatOr(fields[5])
		if pp, ok := byPID[pid]; ok {
			p.Exe, p.ExeDeleted = strings.CutSuffix(pp.exe, " (deleted)")
			p.Cwd = pp.cwd
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

var ssProcessName = regexp.MustCompile(`users:\(\("([^"]+)"`)

// splitHostPort splits ss's address:port, including [v6]:port, *:port and
// address%iface:port.
func splitHostPort(value string) (string, int, bool) {
	idx := strings.LastIndex(value, ":")
	if idx <= 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(value[idx+1:])
	if err != nil {
		return "", 0, false
	}
	host := value[:idx]
	if pct := strings.Index(host, "%"); pct >= 0 {
		host = host[:pct]
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), port, true
}

// ssSocketLine finds the local and peer columns of an ss line whatever
// columns precede them, and the owning process when ss printed one.
func ssSocketLine(line string) (proto, local, peer, process string, ok bool) {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if _, _, okL := splitHostPort(fields[i]); !okL {
			continue
		}
		if _, _, okP := splitHostPort(fields[i+1]); !okP && !strings.HasSuffix(fields[i+1], ":*") {
			continue
		}
		if len(fields) > 0 && (fields[0] == "tcp" || fields[0] == "udp") {
			proto = fields[0]
		}
		rest := strings.Join(fields[i+2:], " ")
		if m := ssProcessName.FindStringSubmatch(rest); m != nil {
			process = m[1]
		}
		return proto, fields[i], fields[i+1], process, true
	}
	return "", "", "", "", false
}

func parseInventoryListeners(output string) []hostInventorySocket {
	out := []hostInventorySocket{}
	seen := map[string]bool{}
	for _, line := range strings.Split(normalizeHostListeners(output), "\n") {
		proto, local, _, process, ok := ssSocketLine(line)
		if !ok {
			continue
		}
		if proto == "" {
			proto = "tcp"
		}
		host, port, _ := splitHostPort(local)
		if host == "*" {
			host = "0.0.0.0"
		}
		s := hostInventorySocket{Proto: proto, Address: host, Port: port, Process: process}
		if seen[s.key()] {
			continue
		}
		seen[s.key()] = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].key() < out[j].key()
	})
	return out
}

// hostInventoryOutboundLimit caps the outbound peers kept per host.
const hostInventoryOutboundLimit = 500

// parseInventoryEstablished splits established TCP connections into inbound
// (local port is a listener) counted per port, and outbound counted per remote
// address, port and process.
func parseInventoryEstablished(lines []string, listeners []hostInventorySocket) ([]hostInventoryPeer, []hostInventoryInbound) {
	listening := map[int]bool{}
	for _, l := range listeners {
		if l.Proto == "tcp" {
			listening[l.Port] = true
		}
	}
	peers := map[string]*hostInventoryPeer{}
	inbound := map[int]int{}
	for _, line := range lines {
		_, local, peer, process, ok := ssSocketLine(line)
		if !ok {
			continue
		}
		_, localPort, _ := splitHostPort(local)
		remote, remotePort, okPeer := splitHostPort(peer)
		if !okPeer {
			continue
		}
		if listening[localPort] {
			inbound[localPort]++
			continue
		}
		key := fmt.Sprintf("%s|%d|%s", remote, remotePort, process)
		if peers[key] == nil {
			peers[key] = &hostInventoryPeer{Remote: remote, Port: remotePort, Process: process}
		}
		peers[key].Connections++
	}
	outbound := make([]hostInventoryPeer, 0, len(peers))
	for _, p := range peers {
		outbound = append(outbound, *p)
	}
	sort.Slice(outbound, func(i, j int) bool {
		if outbound[i].Connections != outbound[j].Connections {
			return outbound[i].Connections > outbound[j].Connections
		}
		return outbound[i].key() < outbound[j].key()
	})
	if len(outbound) > hostInventoryOutboundLimit {
		outbound = outbound[:hostInventoryOutboundLimit]
	}
	in := make([]hostInventoryInbound, 0, len(inbound))
	for port, n := range inbound {
		in = append(in, hostInventoryInbound{Port: port, Connections: n})
	}
	sort.Slice(in, func(i, j int) bool { return in[i].Port < in[j].Port })
	return outbound, in
}

func parseInventoryUnits(lines []string) []hostInventoryUnit {
	out := []hostInventoryUnit{}
	var cur *hostInventoryUnit
	flush := func() {
		if cur != nil && cur.Name != "" {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			flush()
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if cur == nil {
			cur = &hostInventoryUnit{}
		}
		switch key {
		case "Id":
			cur.Name = value
		case "ActiveState":
			cur.Active = value
		case "SubState":
			cur.Sub = value
		// Since is when the unit entered its current state: a unit that
		// failed without ever becoming active has no ActiveEnterTimestamp.
		case "StateChangeTimestamp":
			if value != "" {
				cur.Since = value
			}
		case "ActiveEnterTimestamp":
			if cur.Since == "" {
				cur.Since = value
			}
		case "NRestarts":
			cur.Restarts = int(int64Or(value))
		case "FragmentPath":
			cur.Fragment = value
		}
	}
	flush()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func parseInventoryFiles(lines []string, windowStart time.Time) []hostInventoryFile {
	out := []hostInventoryFile{}
	seen := map[string]bool{}
	for _, line := range lines {
		parts := strings.SplitN(line, "\t", 6)
		if len(parts) != 6 {
			continue
		}
		f := hostInventoryFile{Kind: parts[0], Owner: parts[1], Path: parts[5]}
		mtime := unixTime(parts[2])
		f.ModifiedAt = formatTime(mtime)
		f.InWindow = !mtime.IsZero() && !windowStart.IsZero() && mtime.After(windowStart)
		f.Size = int64Or(parts[3])
		if parts[4] != "-" {
			f.SHA256 = parts[4]
		}
		if seen[f.Kind+f.Path] {
			continue
		}
		seen[f.Kind+f.Path] = true
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func looksLikeISOTime(value string) bool {
	return len(value) >= 19 && value[4] == '-' && value[10] == 'T'
}

// parseInventoryLogins aggregates `last -w --time-format iso` lines by user
// and origin. A local login has no origin column.
func parseInventoryLogins(lines []string) []hostInventoryLogin {
	agg := map[string]*hostInventoryLogin{}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] == "reboot" || fields[0] == "wtmp" || fields[0] == "wtmpdb" || fields[0] == "shutdown" {
			continue
		}
		from, at := "local", ""
		if looksLikeISOTime(fields[2]) {
			at = fields[2]
		} else if len(fields) >= 4 && looksLikeISOTime(fields[3]) {
			from, at = fields[2], fields[3]
		} else {
			continue
		}
		key := fields[0] + "|" + from
		entry := agg[key]
		if entry == nil {
			entry = &hostInventoryLogin{User: fields[0], From: from, First: at, Last: at}
			agg[key] = entry
		}
		entry.Count++
		if at < entry.First {
			entry.First = at
		}
		if at > entry.Last {
			entry.Last = at
		}
	}
	out := make([]hostInventoryLogin, 0, len(agg))
	for _, entry := range agg {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User+out[i].From < out[j].User+out[j].From })
	return out
}

var whoOrigin = regexp.MustCompile(`\(([^)]*)\)\s*$`)

func parseInventorySessions(lines []string) []hostInventorySession {
	out := []hostInventorySession{}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		s := hostInventorySession{User: fields[0], TTY: fields[1]}
		if m := whoOrigin.FindStringSubmatch(line); m != nil {
			s.From = m[1]
		}
		out = append(out, s)
	}
	return out
}

var sudoLine = regexp.MustCompile(`^(\S+)\s+\S+\s+sudo(?:\[\d+\])?:\s+(\S+)\s+:.*?USER=(\S+)\s+;\s+COMMAND=(\S+)`)

// parseInventorySudo aggregates sudo journal lines by user, target user and
// program; the program's arguments are not kept.
func parseInventorySudo(lines []string) []hostInventorySudo {
	agg := map[string]*hostInventorySudo{}
	for _, line := range lines {
		m := sudoLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		at := logTime(m[1])
		command := path.Base(m[4])
		key := m[2] + "|" + m[3] + "|" + command
		entry := agg[key]
		if entry == nil {
			entry = &hostInventorySudo{User: m[2], RunAs: m[3], Command: command, First: at}
			agg[key] = entry
		}
		entry.Count++
		entry.Last = at
	}
	out := make([]hostInventorySudo, 0, len(agg))
	for _, entry := range agg {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].User+out[i].RunAs+out[i].Command < out[j].User+out[j].RunAs+out[j].Command
	})
	return out
}

// hostInventoryLogGroups is how many warning/error groups are kept per host.
const hostInventoryLogGroups = 50

var (
	logLevelJSON   = regexp.MustCompile(`"level"\s*:\s*"([a-zA-Z]+)"`)
	logLevelKV     = regexp.MustCompile(`\blevel=([a-zA-Z]+)`)
	logLevelMist   = regexp.MustCompile(`\b(WARN|FAIL|ERROR|CRIT)[: ]`)
	logMsgKV       = regexp.MustCompile(`\bmsg="([^"]*)"|\bmsg=(\S+)`)
	logErrKV       = regexp.MustCompile(`\berror="([^"]*)"|\berror=(\S+)`)
	logNormalHex   = regexp.MustCompile(`[0-9a-fA-F]{8,}`)
	logNormalDigit = regexp.MustCompile(`[0-9]+`)
)

// hostInventoryLogMessageLimit is how much of a normalized message is kept.
const hostInventoryLogMessageLimit = 160

// classifyLogLine returns the level and the normalized message of one line,
// or ok=false when the line is not a warning or error. JSON lines contribute
// msg and error; others their whole text. Secrets are redacted and hex runs
// and numbers become # so repeats of one message group together.
func classifyLogLine(message string, priority int) (level, normalized string, ok bool) {
	text := strings.TrimSpace(message)
	switch {
	case strings.HasPrefix(text, "{"):
		var fields map[string]any
		if json.Unmarshal([]byte(text), &fields) == nil {
			level = strings.ToLower(fmt.Sprint(fields["level"]))
			msg := stringOf(fields["msg"])
			if msg == "" {
				msg = stringOf(fields["message"])
			}
			if errText, has := fields["error"].(string); has && errText != "" {
				msg += " | " + errText
			}
			text = msg
		} else if m := logLevelJSON.FindStringSubmatch(text); m != nil {
			level = strings.ToLower(m[1])
		}
	case logLevelKV.MatchString(text):
		level = strings.ToLower(logLevelKV.FindStringSubmatch(text)[1])
		msg := ""
		if m := logMsgKV.FindStringSubmatch(text); m != nil {
			msg = m[1] + m[2]
		}
		if m := logErrKV.FindStringSubmatch(text); m != nil {
			msg += " | " + m[1] + m[2]
		}
		if msg != "" {
			text = msg
		}
	case logLevelMist.MatchString(text):
		level = strings.ToLower(logLevelMist.FindStringSubmatch(text)[1])
		if idx := logLevelMist.FindStringIndex(text); idx != nil {
			text = text[idx[0]:]
		}
	}
	switch level {
	case "warn", "warning":
		level = "warn"
	case "error", "fail", "fatal", "panic", "crit":
		level = "error"
	case "":
		switch {
		case priority >= 0 && priority <= 3:
			level = "error"
		case priority == 4:
			level = "warn"
		default:
			return "", "", false
		}
	default:
		return "", "", false
	}
	normalized = redactSecrets(text)
	normalized = logNormalHex.ReplaceAllString(normalized, "#")
	normalized = logNormalDigit.ReplaceAllString(normalized, "#")
	return level, truncateRunes(strings.Join(strings.Fields(normalized), " "), hostInventoryLogMessageLimit), true
}

type journalEntry struct {
	Unit       string          `json:"_SYSTEMD_UNIT"`
	Identifier string          `json:"SYSLOG_IDENTIFIER"`
	Priority   string          `json:"PRIORITY"`
	Message    json.RawMessage `json:"MESSAGE"`
	Realtime   string          `json:"__REALTIME_TIMESTAMP"`
}

// journalMessage decodes MESSAGE, which journalctl prints as a string or, for
// bytes that are not UTF-8, as an array of byte values.
func journalMessage(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bytes []byte
	var ints []int
	if json.Unmarshal(raw, &ints) == nil {
		for _, v := range ints {
			bytes = append(bytes, byte(v))
		}
		return strings.ToValidUTF8(string(bytes), "?")
	}
	return ""
}

// groupInventoryLogs groups journal JSON lines and frameworks-edge container
// log lines by unit, level and normalized message, most frequent first.
func groupInventoryLogs(journalLines, containerLines []string) []hostInventoryLogGroup {
	groups := map[string]*hostInventoryLogGroup{}
	add := func(unit, at, message string, priority int) {
		level, normalized, ok := classifyLogLine(message, priority)
		if !ok {
			return
		}
		key := unit + "\x00" + level + "\x00" + normalized
		g := groups[key]
		if g == nil {
			g = &hostInventoryLogGroup{Unit: unit, Level: level, Message: normalized, First: at}
			groups[key] = g
		}
		g.Count++
		if at != "" && (g.First == "" || at < g.First) {
			g.First = at
		}
		if at > g.Last {
			g.Last = at
		}
	}
	for _, line := range journalLines {
		var entry journalEntry
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		unit := entry.Unit
		if unit == "" {
			unit = entry.Identifier
		}
		priority, err := strconv.Atoi(entry.Priority)
		if err != nil {
			priority = -1
		}
		at := ""
		if us, err := strconv.ParseInt(entry.Realtime, 10, 64); err == nil {
			at = formatTime(time.UnixMicro(us))
		}
		add(unit, at, journalMessage(entry.Message), priority)
	}
	for _, line := range containerLines {
		stamp, message, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		add("frameworks-edge (container)", logTime(stamp), message, -1)
	}
	out := make([]hostInventoryLogGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Unit+out[i].Message < out[j].Unit+out[j].Message
	})
	if len(out) > hostInventoryLogGroups {
		out = out[:hostInventoryLogGroups]
	}
	return out
}

// Tags the sidecar writes on streams Foghorn provisions through the
// managed-stream channel (api_sidecar/internal/control/managed_streams.go,
// managedStreamOwnerTag and managedStreamIDTagPrefix).
const (
	mistManagedOwnerTag    = "fw:managed:foghorn"
	mistManagedStreamIDTag = "fw:stream:"
)

type mistConfigFile struct {
	Streams  map[string]mistConfigStream `json:"streams"`
	AutoPush map[string]json.RawMessage  `json:"auto_push"`
}

type mistConfigStream struct {
	Source   string   `json:"source"`
	Tags     []string `json:"tags"`
	AlwaysOn bool     `json:"always_on"`
}

// parseInventoryMist reads the Mist config down to stream names, the scheme
// and host of each source, the managed-stream tags and the auto-push
// destinations' scheme and host. Nothing else of the file is kept.
func parseInventoryMist(source, config string, active, logTargets []string) *hostInventoryMist {
	m := &hostInventoryMist{ConfigSource: source, Streams: []hostInventoryMistStream{}, AutoPushes: []hostInventoryMistPush{}, ActiveStreams: []string{}}
	if strings.TrimSpace(config) == "" {
		m.ConfigError = "MistServer config is empty or unreadable"
	} else {
		var cfg mistConfigFile
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			m.ConfigError = "MistServer config is not valid JSON"
		}
		for name, s := range cfg.Streams {
			scheme, target := mistSourceSummary(s.Source)
			entry := hostInventoryMistStream{Name: name, SourceScheme: scheme, SourceTarget: target, AlwaysOn: s.AlwaysOn}
			for _, tag := range s.Tags {
				if tag == mistManagedOwnerTag {
					entry.Managed = true
				}
				if strings.HasPrefix(tag, mistManagedStreamIDTag) && len(tag) > len(mistManagedStreamIDTag) {
					entry.StreamIDTag = true
				}
			}
			m.Streams = append(m.Streams, entry)
		}
		sort.Slice(m.Streams, func(i, j int) bool { return m.Streams[i].Name < m.Streams[j].Name })
		for _, raw := range cfg.AutoPush {
			var push struct {
				Stream string `json:"stream"`
				Target string `json:"target"`
			}
			if json.Unmarshal(raw, &push) != nil {
				var pair []any
				if json.Unmarshal(raw, &pair) == nil && len(pair) >= 2 {
					push.Stream, push.Target = stringOf(pair[0]), stringOf(pair[1])
				}
			}
			scheme, host := mistSourceSummary(push.Target)
			m.AutoPushes = append(m.AutoPushes, hostInventoryMistPush{Stream: push.Stream, TargetScheme: scheme, TargetHost: host})
		}
		sort.Slice(m.AutoPushes, func(i, j int) bool {
			return m.AutoPushes[i].Stream+m.AutoPushes[i].TargetHost < m.AutoPushes[j].Stream+m.AutoPushes[j].TargetHost
		})
	}
	for _, name := range active {
		if name = strings.TrimSpace(name); name != "" {
			m.ActiveStreams = append(m.ActiveStreams, name)
		}
	}
	m.ActiveStreams = sortedUnique(m.ActiveStreams)
	m.LogTargets = parseInventoryLogTargets(logTargets)
	return m
}

// mistSourceSummary reduces a Mist source or push target to its scheme and a
// target without credentials, path or query: the host for a URL, the program
// name for an -exec: command, and the path for a local file.
func mistSourceSummary(source string) (scheme, target string) {
	source = strings.TrimSpace(source)
	if source == "" {
		return "", ""
	}
	urlAt := strings.Index(source, "://")
	if execAt := strings.Index(source, "-exec:"); execAt >= 0 && (urlAt < 0 || execAt < urlAt) {
		scheme = strings.ToLower(source[:execAt+5])
		if fields := strings.Fields(source[execAt+6:]); len(fields) > 0 && fields[0] != "<command>" {
			target = path.Base(fields[0])
		}
		return scheme, target
	}
	if rest, ok := strings.CutPrefix(source, "balance:"); ok {
		_, inner := mistSourceSummary(rest)
		return "balance", inner
	}
	if urlAt > 0 {
		return strings.ToLower(source[:urlAt]), urlAuthorityHost(source[urlAt+3:])
	}
	if strings.HasPrefix(source, "/") {
		file, _, _ := strings.Cut(source, "?")
		return "file", file
	}
	if before, _, ok := strings.Cut(source, ":"); ok && !strings.ContainsAny(before, " /") {
		return strings.ToLower(before), ""
	}
	return "other", ""
}

// urlAuthorityHost returns host[:port] of a URL's text after "://", without
// userinfo, path, query or fragment.
func urlAuthorityHost(rest string) string {
	if end := strings.IndexAny(rest, "/?# \"'<>"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	return rest
}

func parseInventoryLogTargets(lines []string) []hostInventoryLogTarget {
	agg := map[string]*hostInventoryLogTarget{}
	for _, line := range lines {
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			continue
		}
		count, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		t := hostInventoryLogTarget{Kind: parts[3], First: logTime(parts[1]), Last: logTime(parts[2])}
		t.Scheme, t.Target = mistSourceSummary(parts[4])
		if t.Kind == "exec" && t.Target == "" {
			t.Target = "<command>"
		}
		key := t.Kind + "|" + t.Scheme + "|" + t.Target
		if existing := agg[key]; existing != nil {
			existing.Count += count
			if t.First != "" && (existing.First == "" || t.First < existing.First) {
				existing.First = t.First
			}
			if t.Last > existing.Last {
				existing.Last = t.Last
			}
			continue
		}
		t.Count = count
		agg[key] = &t
	}
	out := make([]hostInventoryLogTarget, 0, len(agg))
	for _, t := range agg {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Kind+out[i].describe() < out[j].Kind+out[j].describe()
	})
	return out
}

var (
	secretURL      = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*)://([^\s"'<>]+)`)
	secretKeyValue = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:pass|secret|token|key|auth|cred|sig)[A-Za-z0-9_.-]*)=([^\s&"']+)`)
	secretFlag     = regexp.MustCompile(`(?i)(--?[A-Za-z0-9-]*(?:pass|secret|token|key|auth|cred)[A-Za-z0-9-]*)(\s+|=)([^\s-][^\s]*)`)
	secretQuery    = regexp.MustCompile(`(\S)\?[^\s"']+`)
	secretToken    = regexp.MustCompile(`[A-Za-z0-9_+-]{32,}={0,2}`)
	// xmlErrorBody is an S3-style XML error document, possibly cut short by
	// the logger; xmlErrorCode is its Code element.
	xmlErrorBody = regexp.MustCompile(`(?s)(?:<\?xml[^>]*\?>\s*)?<Error>.*?(?:</Error>|$)`)
	xmlErrorCode = regexp.MustCompile(`<Code>([A-Za-z0-9.]{1,64})</Code>`)
)

// redactSecrets reduces an XML error document to its Code element, URLs to
// scheme://host, drops query strings, and replaces credential-like key=value
// pairs and flags and long tokens (32 characters or more, which covers stream
// keys, hashes and base64 secrets) with <redacted>. An error code such as
// RequestTimeTooSkewed is the diagnostic; the rest of the document can carry
// the access key id and the string that was signed.
func redactSecrets(text string) string {
	text = xmlErrorBody.ReplaceAllStringFunc(text, func(body string) string {
		if m := xmlErrorCode.FindStringSubmatch(body); m != nil {
			return "<Error><Code>" + m[1] + "</Code></Error>"
		}
		return "<Error></Error>"
	})
	text = secretURL.ReplaceAllStringFunc(text, func(match string) string {
		m := secretURL.FindStringSubmatch(match)
		return strings.ToLower(m[1]) + "://" + urlAuthorityHost(m[2])
	})
	text = secretKeyValue.ReplaceAllString(text, "$1=<redacted>")
	text = secretFlag.ReplaceAllString(text, "$1$2<redacted>")
	text = secretQuery.ReplaceAllString(text, "$1?<redacted>")
	return secretToken.ReplaceAllString(text, "<redacted>")
}

// int64Or, floatOr and stringOf read a probe value; a field the host left
// out or printed in another form reads as zero.
func int64Or(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func floatOr(value string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	return v
}

func stringOf(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}
