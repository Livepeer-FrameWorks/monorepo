package cmd

import (
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

// Real `chronyc -n -c tracking` / `chronyc -n -c sources` output from
// Ubuntu 24.04's chrony 4.5.
const (
	clockTrackingSynced = "B933C03E,185.51.192.62,3,1796863828.766720417,-0.000120630,0.000045003,0.000045003,0.000,18.333,1000000.000,0.008088741,0.000327381,2.0,Normal\n"
	clockSourcesHealthy = `^,+,185.125.190.57,2,6,17,18,0.000248710,0.000293713,0.009956188
^,-,91.189.91.157,2,6,17,18,0.000925485,0.000970488,0.059194826
^,+,185.125.190.56,2,6,17,18,-0.000032863,0.000012140,0.009314590
^,*,185.51.192.62,2,6,17,17,-0.000400147,-0.000355144,0.004528569
`
)

func clockOutput(tracking, sources, yb string) string {
	out := tracking + clockSectionSources + "\n" + sources
	if yb != "" {
		out += clockSectionYugabyte + "\n" + yb
	}
	return out
}

func evaluateClock(t *testing.T, output string, tserver bool) (status, detail string) {
	t.Helper()
	probe, err := parseClockProbe(output, tserver)
	if err != nil {
		t.Fatalf("parseClockProbe: %v", err)
	}
	r := evaluateClockProbe(probe)
	return r.Status, r.Error + r.Message
}

func TestClockProbeHealthyHost(t *testing.T) {
	yb := "hybrid_clock_skew{metric_id=\"yb.tabletserver\",metric_type=\"server\",exported_instance=\"yuga-eu-1:9100\"} 0 1796863828000\n"
	status, detail := evaluateClock(t, clockOutput(clockTrackingSynced, clockSourcesHealthy, yb), true)
	if status != "healthy" {
		t.Fatalf("status %s (%s), want healthy", status, detail)
	}
	if !strings.Contains(detail, "4 sources selectable") || !strings.Contains(detail, "hybrid clock skew 0s") {
		t.Errorf("message %q lacks the selectable sources or the hybrid clock skew", detail)
	}
}

// yuga-eu-1 on 2026-12-09: chrony lost its majority ("Can't synchronise: no
// majority") with its pool servers marked falsetickers, and the clock ran
// 0.9s away from its peers until yb-tserver aborted.
func TestClockProbeReportsTheYugaEU1Incident(t *testing.T) {
	unsynced := "00000000,,0,0.000000000,0.000000000,0.000000000,0.000000000,-12.345,0.000,0.000,1.000000000,1.000000000,0.0,Not synchronised\n"
	sources := `^,x,185.125.190.57,2,10,377,40,0.8,0.8,0.01
^,x,185.125.190.58,2,10,377,40,0.8,0.8,0.01
^,?,91.189.91.157,2,10,0,900,0,0,0
`
	yb := "hybrid_clock_skew{metric_id=\"yb.tabletserver\"} 917000 1796863828000\n"
	status, detail := evaluateClock(t, clockOutput(unsynced, sources, yb), true)
	if status != "unhealthy" {
		t.Fatalf("status %s (%s), want unhealthy", status, detail)
	}
	for _, want := range []string{"not synchronised", "0 of 3 time sources selectable", "falsetickers: 185.125.190.57, 185.125.190.58", "hybrid clock skew 917ms"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q lacks %q", detail, want)
		}
	}
}

func TestClockProbeErrorBounds(t *testing.T) {
	for name, tc := range map[string]struct {
		offset, delay, dispersion string
		want                      string
	}{
		"inside the warning bound": {"0.010000000", "0.020000000", "0.005000000", "healthy"},
		// 40ms offset + 10ms half round trip + 5ms dispersion.
		"past the warning bound":  {"-0.040000000", "0.020000000", "0.005000000", "degraded"},
		"half YugabyteDB's bound": {"0.240000000", "0.020000000", "0.005000000", "unhealthy"},
	} {
		tracking := "B933C03E,185.51.192.62,3,1796863828.0," + tc.offset + ",0,0,0,0,0," + tc.delay + "," + tc.dispersion + ",64.0,Normal\n"
		if status, detail := evaluateClock(t, clockOutput(tracking, clockSourcesHealthy, ""), false); status != tc.want {
			t.Errorf("%s: status %s (%s), want %s", name, status, detail, tc.want)
		}
	}
}

func TestClockProbeHybridSkewBounds(t *testing.T) {
	for skew, want := range map[string]string{"0": "healthy", "60000": "degraded", "300000": "unhealthy"} {
		yb := "hybrid_clock_skew{metric_id=\"yb.tabletserver\"} " + skew + " 1\n"
		if status, detail := evaluateClock(t, clockOutput(clockTrackingSynced, clockSourcesHealthy, yb), true); status != want {
			t.Errorf("hybrid_clock_skew %sus: status %s (%s), want %s", skew, status, detail, want)
		}
	}
	if status, detail := evaluateClock(t, clockOutput(clockTrackingSynced, clockSourcesHealthy, "unreachable\n"), true); status != "degraded" || !strings.Contains(detail, "unreachable") {
		t.Errorf("unreachable tserver: status %s (%s), want degraded", status, detail)
	}
}

func TestClockProbeTooFewSelectableSources(t *testing.T) {
	sources := "^,*,185.51.192.62,2,6,17,17,0,0,0.004\n^,?,1.2.3.4,0,6,0,0,0,0,0\n^,~,5.6.7.8,2,6,17,17,0,0,0.5\n"
	status, detail := evaluateClock(t, clockOutput(clockTrackingSynced, sources, ""), false)
	if status != "degraded" || !strings.Contains(detail, "1 of 3 time sources selectable") {
		t.Fatalf("status %s (%s), want degraded on 1 selectable source", status, detail)
	}
}

func TestClockProbeWithoutChrony(t *testing.T) {
	if status, _ := evaluateClock(t, "nochrony\n", false); status != "unhealthy" {
		t.Fatalf("host without chronyc: status %s, want unhealthy", status)
	}
}

func TestClockProbeCommandReadsTServerOnlyOnTServerHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"yb-1": {Name: "yb-1"}, "app-1": {Name: "app-1"}},
		Infrastructure: inventory.InfrastructureConfig{Postgres: &inventory.PostgresConfig{
			Enabled: true, Engine: "yugabyte", Nodes: []inventory.PostgresNode{{Host: "yb-1"}},
		}},
	}
	url := yugabyteTServerMetricsURL(manifest, "yb-1")
	if !strings.Contains(url, ":11000/prometheus-metrics?") || !strings.Contains(url, "metrics=hybrid_clock_skew") {
		t.Fatalf("tserver metrics URL %q", url)
	}
	if !strings.Contains(clockProbeCommand(url), "curl -fsS") {
		t.Errorf("probe on a tserver host does not read the tserver metrics")
	}
	if got := yugabyteTServerMetricsURL(manifest, "app-1"); got != "" {
		t.Errorf("app host tserver URL %q, want none", got)
	}
	if strings.Contains(clockProbeCommand(""), "curl") {
		t.Errorf("probe on a non-tserver host reads tserver metrics")
	}
}
