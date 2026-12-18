package provisioner

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// nodeTuningDefaults reads the node_tuning role defaults.
func nodeTuningDefaults(t *testing.T) map[string]any {
	t.Helper()
	var defaults map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"node_tuning/defaults/main.yml")), &defaults); err != nil {
		t.Fatal(err)
	}
	return defaults
}

// renderChronyConf renders the managed chrony.conf for a Debian host of the
// given DMI system vendor, with the role's own defaults, the way
// tasks/timesync.yml resolves them.
func renderChronyConf(t *testing.T, vendor string) string {
	t.Helper()
	defaults := nodeTuningDefaults(t)
	for _, key := range []string{"node_tuning_chrony_nts_servers", "node_tuning_chrony_pools", "node_tuning_chrony_minsources", "node_tuning_chrony_provider_servers_by_vendor", "node_tuning_timesync_by_family"} {
		if _, ok := defaults[key]; !ok {
			t.Fatalf("node_tuning defaults lack %s: the role does not manage chrony's sources", key)
		}
	}
	vars := map[string]any{
		"node_tuning_chrony_nts_servers": defaults["node_tuning_chrony_nts_servers"],
		"node_tuning_chrony_pools":       defaults["node_tuning_chrony_pools"],
		"node_tuning_chrony_minsources":  defaults["node_tuning_chrony_minsources"],
		"node_tuning_timesync":           defaults["node_tuning_timesync_by_family"].(map[string]any)["Debian"],
	}
	provider := []any{}
	if servers, ok := defaults["node_tuning_chrony_provider_servers_by_vendor"].(map[string]any)[vendor]; ok {
		provider = servers.([]any)
	}
	vars["node_tuning_chrony_provider_servers"] = provider
	return renderRoleTemplate(t, "node_tuning/templates/chrony.conf.j2", vars)
}

// chronyDirectives returns the rendered file's directive lines, comments and
// blank lines dropped.
func chronyDirectives(conf string) []string {
	var out []string
	for line := range strings.SplitSeq(conf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.Join(strings.Fields(line), " "))
	}
	return out
}

// yuga-eu-1 ran Ubuntu's default chrony.conf: four pools, minsources 1 and a
// 3s maxdistance. When the pool servers it had turned falsetickers chrony
// lost its majority, the clock ran 0.9s away from yuga-eu-2/3, and yb-tserver
// aborted 85 times on "Too big clock skew ... max allowed is 0.500s". The
// managed file names enough independent sources (NTS from three operators,
// the provider's own servers, nearby pool servers), needs three of them to
// agree before the clock moves, and rejects any source whose error could
// reach the skew bound.
func TestNodeTuningChronyNeedsAgreeingIndependentSources(t *testing.T) {
	directives := chronyDirectives(renderChronyConf(t, "Hetzner"))
	for _, want := range []string{
		"server time.cloudflare.com iburst nts minpoll 4 maxpoll 4 maxdelay 0.1",
		"server nts.netnod.se iburst nts minpoll 4 maxpoll 4 maxdelay 0.1",
		"server ptbtime1.ptb.de iburst nts minpoll 4 maxpoll 4 maxdelay 0.1",
		"server ntp1.hetzner.de iburst minpoll 4 maxpoll 4 maxdelay 0.1",
		"server ntp2.hetzner.com iburst minpoll 4 maxpoll 4 maxdelay 0.1",
		"server ntp3.hetzner.net iburst minpoll 4 maxpoll 4 maxdelay 0.1",
		"pool ntp.ubuntu.com iburst maxsources 3 maxpoll 8",
		"pool pool.ntp.org iburst maxsources 3 maxpoll 8",
		"minsources 3",
		"maxdistance 0.1",
		"maxclockerror 50",
		"authselectmode ignore",
		"leapsecmode slew",
		"rtcsync",
		"driftfile /var/lib/chrony/chrony.drift",
	} {
		if !slices.Contains(directives, want) {
			t.Errorf("chrony.conf lacks %q; directives: %q", want, directives)
		}
	}
	// A sourcedir, confdir or include would let distro, DHCP or sources.d
	// servers join the selection outside these rules.
	outside := regexp.MustCompile(`^(sourcedir|confdir|include)\b`)
	for _, d := range directives {
		if outside.MatchString(d) {
			t.Errorf("chrony.conf loads sources from outside the managed file: %q", d)
		}
	}
}

// On 2026-12-18 a host-side pause left yuga-eu-2's clock 2.885 s behind true
// time. chrony needed 90 s of post-jump samples to select a source again,
// then, with `makestep 0.1 3` spent at boot, slewed for another 23 s, and
// yb-tserver aborted 12 times on "Too big clock skew". Stepping on every
// update past 100 ms removes the slew: a forward step cannot abort a tserver,
// and a backward step past 500 ms happens only on a clock that already runs
// that far ahead, where every peer that receives its hybrid time aborts
// until the clock is back. In the clknetsim reproduction of the incident the
// clock stays out of the 500 ms bound for 83 s on average instead of 106 s,
// and for 94 s instead of 208 s after a 10 s jump.
func TestNodeTuningChronyStepsOnEveryUpdate(t *testing.T) {
	var makestep []string
	for _, d := range chronyDirectives(renderChronyConf(t, "Hetzner")) {
		if strings.HasPrefix(d, "makestep ") {
			makestep = append(makestep, d)
		}
	}
	if !slices.Equal(makestep, []string{"makestep 0.1 -1"}) {
		t.Fatalf("chrony.conf makestep directives = %q, want [\"makestep 0.1 -1\"]: a clock that jumps on a running host must be stepped back to true time, not slewed at 83 ms/s", makestep)
	}
}

// A host whose vendor has no provider servers still has a majority of
// independent sources: four NTS servers and two pools.
func TestNodeTuningChronyWithoutProviderServers(t *testing.T) {
	directives := chronyDirectives(renderChronyConf(t, "QEMU"))
	var servers, pools int
	for _, d := range directives {
		if strings.Contains(d, "hetzner") {
			t.Errorf("non-Hetzner host polls %q", d)
		}
		switch {
		case strings.HasPrefix(d, "server "):
			servers++
		case strings.HasPrefix(d, "pool "):
			pools++
		}
	}
	if servers < 4 || pools < 2 {
		t.Fatalf("chrony.conf names %d servers and %d pools, want at least 4 and 2: %q", servers, pools, directives)
	}
}

// Platform hosts converge node_tuning under the provision tags, so the
// managed chrony configuration has to run under them; edge nodes keep their
// own time sync.
func TestNodeTuningManagesChronyOnPlatformHosts(t *testing.T) {
	tasks := playbookTasksUnderTags(t, "playbooks/node_tuning.yml", provisionTags, nil)
	if !slices.Contains(tasks, "Node_tuning | write managed chrony configuration") {
		t.Errorf("provision tags %v do not render chrony.conf; tasks run: %q", provisionTags, tasks)
	}
	if got := nodeTuningDefaults(t)["node_tuning_manage_timesync"]; got != "{{ node_tuning_profile == 'core' }}" {
		t.Errorf("node_tuning_manage_timesync = %v, want it on for the core profile", got)
	}
}

// The yugabyte role used to install the distro's chrony with its default
// pools when no time-sync daemon ran, and to leave a running one as it found
// it. It now applies node_tuning's managed configuration itself.
func TestYugabyteRoleAppliesManagedChrony(t *testing.T) {
	var tasks []map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"yugabyte/tasks/install.yml")), &tasks); err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		include, ok := task["ansible.builtin.include_role"].(map[string]any)
		if ok && include["name"] == "frameworks.infra.node_tuning" && include["tasks_from"] == "timesync" {
			return
		}
	}
	t.Fatal("yugabyte install tasks do not include node_tuning's timesync tasks")
}

// The stack runner stands in for the platform hosts the CLI doctor scenario
// audits, so its chronyd runs the file node_tuning renders for a host without
// provider servers; the doctor's clock check then reads a managed chrony.
func TestStackRunnerChronyIsNodeTuningConfig(t *testing.T) {
	want := chronyDirectives(renderChronyConf(t, "QEMU"))
	got := chronyDirectives(readRepoFile(t, "scripts/stack/chrony.conf"))
	if !slices.Equal(got, want) {
		t.Fatalf("scripts/stack/chrony.conf differs from node_tuning's rendering\n got: %q\nwant: %q", got, want)
	}
}
