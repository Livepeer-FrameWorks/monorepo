package cmd

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	fwssh "frameworks/cli/pkg/ssh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// Clock bounds the doctor applies to every platform host. A yb-tserver aborts
// once a peer's hybrid time runs more than max_clock_skew_usec (500ms) ahead
// of its own clock, and two hosts can err in opposite directions, so half the
// bound is the most one host may be off. The warning bound matches the
// HostClockNotSynchronised alert.
const (
	clockErrorUnhealthy = 250 * time.Millisecond
	clockErrorWarning   = 50 * time.Millisecond
	// clockMinSelectable is the minsources node_tuning renders into chrony:
	// with fewer selectable sources chrony stops updating the clock.
	clockMinSelectable = 3
)

const clockSectionSources = "--sources--"
const clockSectionYugabyte = "--yb-tserver--"

// clockProbeCommand reads chrony's tracking and source state and, when
// tserverURL is set, the yb-tserver's hybrid_clock_skew gauge. A host without
// chronyc prints "nochrony".
func clockProbeCommand(tserverURL string) string {
	cmd := `command -v chronyc >/dev/null 2>&1 || { echo nochrony; exit 0; }; chronyc -n -c tracking; echo ` + clockSectionSources + `; chronyc -n -c sources`
	if tserverURL != "" {
		cmd += `; echo ` + clockSectionYugabyte + `; curl -fsS --max-time 5 '` + tserverURL + `' || echo unreachable`
	}
	return cmd
}

// chronyTracking is the part of `chronyc -c tracking` the check reads.
type chronyTracking struct {
	ReferenceName  string
	Offset         time.Duration // signed system clock offset from NTP time
	RootDelay      time.Duration
	RootDispersion time.Duration
	LeapStatus     string
}

// synchronised reports whether chronyd has a reference it disciplines the
// clock from.
func (t chronyTracking) synchronised() bool {
	return t.LeapStatus != "Not synchronised" && t.ReferenceName != ""
}

// maxError bounds how far the system clock may be from true time: the offset
// plus half the round trip and the dispersion accumulated to the reference.
func (t chronyTracking) maxError() time.Duration {
	off := t.Offset
	if off < 0 {
		off = -off
	}
	return off + t.RootDelay/2 + t.RootDispersion
}

// chronySources counts `chronyc -c sources` rows by selection state.
type chronySources struct {
	Total        int
	Selectable   int      // '*' selected, '+' combined, '-' selectable but not combined
	Falsetickers []string // 'x'
	Unusable     int      // '?' unreachable or not yet measured, '~' too variable
}

type clockProbe struct {
	NoChrony     bool
	Tracking     chronyTracking
	Sources      chronySources
	TServer      bool
	TServerError string
	HybridSkew   time.Duration
}

func parseSeconds(field string) (time.Duration, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(field), 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(math.Round(v * float64(time.Second))), nil
}

// parseChronyTracking reads the CSV line of `chronyc -c tracking`: reference
// ID, reference name, stratum, reference time, system time offset, last
// offset, RMS offset, frequency, residual frequency, skew, root delay, root
// dispersion, update interval, leap status.
func parseChronyTracking(line string) (chronyTracking, error) {
	fields := strings.Split(strings.TrimSpace(line), ",")
	if len(fields) < 14 {
		return chronyTracking{}, fmt.Errorf("chronyc tracking: %d fields in %q, want 14", len(fields), strings.TrimSpace(line))
	}
	var t chronyTracking
	var err error
	t.ReferenceName = strings.TrimSpace(fields[1])
	if strings.Trim(fields[0], "0") == "" {
		t.ReferenceName = ""
	}
	if t.Offset, err = parseSeconds(fields[4]); err != nil {
		return t, fmt.Errorf("chronyc tracking system time %q: %w", fields[4], err)
	}
	if t.RootDelay, err = parseSeconds(fields[10]); err != nil {
		return t, fmt.Errorf("chronyc tracking root delay %q: %w", fields[10], err)
	}
	if t.RootDispersion, err = parseSeconds(fields[11]); err != nil {
		return t, fmt.Errorf("chronyc tracking root dispersion %q: %w", fields[11], err)
	}
	t.LeapStatus = strings.TrimSpace(fields[13])
	return t, nil
}

// parseChronySources counts the rows of `chronyc -c sources`, whose second
// field is the selection state.
func parseChronySources(text string) chronySources {
	var s chronySources
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 3 {
			continue
		}
		s.Total++
		switch fields[1] {
		case "*", "+", "-":
			s.Selectable++
		case "x":
			s.Falsetickers = append(s.Falsetickers, fields[2])
		default:
			s.Unusable++
		}
	}
	return s
}

// parseHybridClockSkew returns the hybrid_clock_skew gauge (microseconds) of a
// yb-tserver /prometheus-metrics body.
func parseHybridClockSkew(body string) (time.Duration, error) {
	for line := range strings.SplitSeq(body, "\n") {
		if !strings.HasPrefix(line, "hybrid_clock_skew") {
			continue
		}
		rest := strings.TrimPrefix(line, "hybrid_clock_skew")
		if i := strings.LastIndex(rest, "}"); i >= 0 {
			rest = rest[i+1:]
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			break
		}
		usec, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return 0, fmt.Errorf("hybrid_clock_skew %q: %w", fields[0], err)
		}
		return time.Duration(usec) * time.Microsecond, nil
	}
	return 0, fmt.Errorf("no hybrid_clock_skew in the tserver metrics")
}

// parseClockProbe splits clockProbeCommand output into its sections.
func parseClockProbe(output string, tserver bool) (clockProbe, error) {
	p := clockProbe{TServer: tserver}
	if strings.TrimSpace(output) == "nochrony" {
		p.NoChrony = true
		return p, nil
	}
	trackingText, rest, _ := strings.Cut(output, clockSectionSources)
	sourcesText, ybText, _ := strings.Cut(rest, clockSectionYugabyte)
	tracking, err := parseChronyTracking(trackingText)
	if err != nil {
		return p, err
	}
	p.Tracking = tracking
	p.Sources = parseChronySources(sourcesText)
	if tserver {
		ybText = strings.TrimSpace(ybText)
		if ybText == "unreachable" || ybText == "" {
			p.TServerError = "yb-tserver metrics unreachable"
		} else if p.HybridSkew, err = parseHybridClockSkew(ybText); err != nil {
			p.TServerError = err.Error()
		}
	}
	return p, nil
}

// evaluateClockProbe turns one host's probe into a check result: unhealthy
// when chrony is missing or unsynchronised, or when the clock error or the
// tserver's hybrid clock skew reaches clockErrorUnhealthy; degraded when one
// reaches clockErrorWarning, chrony has fewer than clockMinSelectable
// selectable sources, or the tserver metrics cannot be read.
func evaluateClockProbe(p clockProbe) *health.CheckResult {
	result := &health.CheckResult{Name: "clock_sync", CheckedAt: time.Now(), Metadata: map[string]string{"access": "ssh-chronyc"}}
	if p.NoChrony {
		result.Status, result.Error = "unhealthy", "chronyc not found: the host's clock is not disciplined by the chrony configuration node tuning manages"
		return result
	}
	t := p.Tracking
	maxErr := t.maxError()
	result.Metadata["reference"] = t.ReferenceName
	result.Metadata["offset"] = t.Offset.String()
	result.Metadata["max_error"] = maxErr.String()
	result.Metadata["selectable_sources"] = strconv.Itoa(p.Sources.Selectable)
	if p.TServer && p.TServerError == "" {
		result.Metadata["hybrid_clock_skew"] = p.HybridSkew.String()
	}

	var problems, warnings []string
	if !t.synchronised() {
		problems = append(problems, fmt.Sprintf("chrony is not synchronised (leap status %q)", t.LeapStatus))
	} else if maxErr >= clockErrorUnhealthy {
		problems = append(problems, fmt.Sprintf("clock error up to %s (offset %s) reaches %s", maxErr, t.Offset, clockErrorUnhealthy))
	} else if maxErr >= clockErrorWarning {
		warnings = append(warnings, fmt.Sprintf("clock error up to %s (offset %s) exceeds %s", maxErr, t.Offset, clockErrorWarning))
	}
	if p.Sources.Selectable < clockMinSelectable {
		warnings = append(warnings, fmt.Sprintf("%d of %d time sources selectable, chrony needs %d to update the clock", p.Sources.Selectable, p.Sources.Total, clockMinSelectable))
	}
	if len(p.Sources.Falsetickers) > 0 {
		warnings = append(warnings, "falsetickers: "+strings.Join(p.Sources.Falsetickers, ", "))
	}
	if p.TServer {
		switch {
		case p.TServerError != "":
			warnings = append(warnings, p.TServerError)
		case p.HybridSkew >= clockErrorUnhealthy:
			problems = append(problems, fmt.Sprintf("yb-tserver hybrid clock skew %s reaches %s; the tserver aborts at 500ms", p.HybridSkew, clockErrorUnhealthy))
		case p.HybridSkew >= clockErrorWarning:
			warnings = append(warnings, fmt.Sprintf("yb-tserver hybrid clock skew %s exceeds %s", p.HybridSkew, clockErrorWarning))
		}
	}

	switch {
	case len(problems) > 0:
		result.Status = "unhealthy"
		result.Error = strings.Join(append(problems, warnings...), "; ")
	case len(warnings) > 0:
		result.Status = "degraded"
		result.Error = strings.Join(warnings, "; ")
	default:
		result.OK, result.Status = true, "healthy"
		result.Message = fmt.Sprintf("synchronised to %s, offset %s, error up to %s, %d sources selectable", t.ReferenceName, t.Offset, maxErr, p.Sources.Selectable)
		if p.TServer {
			result.Message += fmt.Sprintf(", hybrid clock skew %s", p.HybridSkew)
		}
	}
	return result
}

func checkClockSync(ctx context.Context, runner func() (fwssh.Runner, error), tserverURL string) *health.CheckResult {
	r, err := runner()
	if err != nil {
		return &health.CheckResult{Name: "clock_sync", Status: "unhealthy", Error: fmt.Sprintf("ssh connect: %v", err), CheckedAt: time.Now()}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := r.Run(probeCtx, clockProbeCommand(tserverURL))
	if err != nil || res == nil || res.ExitCode != 0 {
		return &health.CheckResult{Name: "clock_sync", Status: "unhealthy", Error: "read clock state: " + diagnosticCommandError(res, err), CheckedAt: time.Now()}
	}
	probe, err := parseClockProbe(res.Stdout, tserverURL != "")
	if err != nil {
		return &health.CheckResult{Name: "clock_sync", Status: "unhealthy", Error: err.Error(), CheckedAt: time.Now()}
	}
	return evaluateClockProbe(probe)
}

// yugabyteTServerMetricsURL is the hybrid_clock_skew endpoint of the
// yb-tserver on hostName, reached from that host the way vmagent scrapes it;
// empty when the host runs no tserver.
func yugabyteTServerMetricsURL(manifest *inventory.Manifest, hostName string) string {
	if manifest == nil {
		return ""
	}
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled || !pg.IsYugabyte() {
		return ""
	}
	for _, node := range pg.Nodes {
		if node.Host != hostName {
			continue
		}
		address := manifestMeshHostname(manifest, hostName)
		if address == "" {
			address = "127.0.0.1"
		}
		return fmt.Sprintf("http://%s:%d/prometheus-metrics?show_help=false&metrics=hybrid_clock_skew", address, servicedefs.YugabyteTServerWebPort)
	}
	return ""
}

// doctorClockChecks audits chrony on every platform host, and the hybrid
// clock skew on each yb-tserver. Edge nodes keep their own time sync.
func doctorClockChecks(pool *fwssh.Pool, manifest *inventory.Manifest, targets []diagnoseHost) []doctorCheck {
	checks := make([]doctorCheck, 0, len(targets))
	for _, target := range targets {
		if target.Edge {
			continue
		}
		host := target.Host
		label := "Clock on " + target.Name
		tserverURL := yugabyteTServerMetricsURL(manifest, target.Name)
		checks = append(checks, doctorCheck{name: label, run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(checkClockSync(ctx, func() (fwssh.Runner, error) { return getRunner(host, pool) }, tserverURL), ux.NextStep{
				Cmd: "frameworks cluster provision",
				Why: "Node tuning renders the managed chrony sources; on the host, `chronyc -n sources` shows which sources are unreachable or falsetickers.",
			})
		}})
	}
	return checks
}
