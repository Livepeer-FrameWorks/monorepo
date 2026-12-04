package cmd

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"frameworks/cli/pkg/ssh"
)

// The mesh health gate reads four things on every Privateer host: the unit is
// active, the system resolver answers for quartermaster.internal, wg0 allows
// every expected peer, and the route to every other gated host leaves through
// wg0. Each host answers all of them in one command, and the hosts are asked
// at once: asked one command and one host at a time the gate cost a new SSH
// connection per question, which grew with the square of the host count.

// meshProbeConcurrency bounds how many hosts the gate asks at once.
const meshProbeConcurrency = 8

// meshHostProbe is one host's answer to meshProbeScript.
type meshHostProbe struct {
	// Active is `systemctl is-active frameworks-privateer`.
	Active string
	// Resolved is the address quartermaster.internal resolves to, empty when
	// it does not resolve, or meshProbeMissingGetent.
	Resolved string
	// AllowedIPs is `wg show wg0 allowed-ips`; AllowedIPsErr is set instead
	// when it could not be read. Both are empty when the script did not ask.
	AllowedIPs    string
	AllowedIPsErr string
	// Routes maps a peer address to meshRouteViaWG, or to the route the host
	// uses instead.
	Routes map[string]string
}

const (
	meshProbeMissingGetent = "MISSING_GETENT"
	meshRouteViaWG         = "OK"
)

// meshProbeScript renders the one command a host answers the gate with. Each
// answer is a line of tab-separated fields, so one failed read never hides
// the others.
func meshProbeScript(readAllowedIPs bool, peerIPs []string) string {
	var b strings.Builder
	b.WriteString(`printf 'active\t%s\n' "$(systemctl is-active frameworks-privateer 2>/dev/null | head -n1)"` + "\n")
	b.WriteString(`if command -v getent >/dev/null 2>&1; then printf 'dns\t%s\n' "$(getent hosts quartermaster.internal 2>/dev/null | awk '{print $1}' | head -n1)"; else printf 'dns\t` + meshProbeMissingGetent + `\n'; fi` + "\n")
	if readAllowedIPs {
		b.WriteString(`if allowed=$( { ` + meshAllowedIPsCommand() + `; } 2>&1 ); then printf '%s\n' "$allowed" | while IFS= read -r line; do printf 'wg\t%s\n' "$line"; done; else printf 'wg-error\t%s\n' "$(printf '%s' "$allowed" | tr '\n' ' ')"; fi` + "\n")
	}
	if len(peerIPs) > 0 {
		quoted := make([]string, 0, len(peerIPs))
		for _, ip := range peerIPs {
			quoted = append(quoted, ssh.ShellQuote(ip))
		}
		b.WriteString(`for peer in ` + strings.Join(quoted, " ") + `; do route=$(ip route get "$peer" 2>&1); case "$route" in *' dev wg0 '*) printf 'route\t%s\t` + meshRouteViaWG + `\n' "$peer";; *) printf 'route\t%s\t%s\n' "$peer" "$(printf '%s' "$route" | tr '\n' ' ')";; esac; done` + "\n")
	}
	return b.String()
}

func parseMeshProbe(stdout string) meshHostProbe {
	probe := meshHostProbe{Routes: map[string]string{}}
	var allowed []string
	for line := range strings.SplitSeq(stdout, "\n") {
		fields := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 3)
		switch fields[0] {
		case "active":
			if len(fields) > 1 {
				probe.Active = strings.TrimSpace(fields[1])
			}
		case "dns":
			if len(fields) > 1 {
				probe.Resolved = strings.TrimSpace(fields[1])
			}
		case "wg":
			if len(fields) > 1 {
				allowed = append(allowed, strings.Join(fields[1:], "\t"))
			}
		case "wg-error":
			probe.AllowedIPsErr = "unreadable"
			if len(fields) > 1 && strings.TrimSpace(fields[1]) != "" {
				probe.AllowedIPsErr = strings.TrimSpace(fields[1])
			}
		case "route":
			if len(fields) == 3 {
				probe.Routes[fields[1]] = strings.TrimSpace(fields[2])
			}
		}
	}
	probe.AllowedIPs = strings.Join(allowed, "\n")
	return probe
}

// meshProbeProblems lists what probe shows wrong on hostName. expectedPeers
// maps the name of every peer wg0 must allow to its mesh address; routedPeers
// maps every other gated host to the address its route must reach through
// wg0. A host whose Privateer is down or whose resolver fails reports only
// that, as the remaining reads say nothing more then.
func meshProbeProblems(hostName string, probe meshHostProbe, expectedPeers, routedPeers map[string]string) []string {
	active := probe.Active
	if active == "" {
		active = "inactive"
	}
	if active != "active" {
		return []string{fmt.Sprintf("%s: privateer is %s", hostName, active)}
	}
	switch probe.Resolved {
	case meshProbeMissingGetent:
		return []string{fmt.Sprintf("%s: 'getent' is not installed - required for mesh DNS verification", hostName)}
	case "":
		return []string{fmt.Sprintf("%s: system resolver cannot resolve 'quartermaster.internal'", hostName)}
	}
	var problems []string
	if len(expectedPeers) > 0 {
		if probe.AllowedIPsErr != "" {
			problems = append(problems, fmt.Sprintf("%s: cannot read wg0 peer allowed-ips: %s", hostName, probe.AllowedIPsErr))
		} else {
			for _, peerName := range slices.Sorted(maps.Keys(expectedPeers)) {
				if peerIP := expectedPeers[peerName]; !strings.Contains(probe.AllowedIPs, peerIP+"/32") {
					problems = append(problems, fmt.Sprintf("%s: expected mesh peer %s (%s/32) is missing from wg0 allowed-ips", hostName, peerName, peerIP))
				}
			}
		}
	}
	for _, peerName := range slices.Sorted(maps.Keys(routedPeers)) {
		peerIP := routedPeers[peerName]
		if route := probe.Routes[peerIP]; route != meshRouteViaWG {
			if route == "" {
				route = "no answer"
			}
			problems = append(problems, fmt.Sprintf("%s: mesh route to %s (%s) is not via wg0: %s", hostName, peerName, peerIP, route))
		}
	}
	return problems
}
