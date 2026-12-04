package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// countingRole is a role provisioner the way the release stages see one: it
// names its checks, reports every task converged unless drifted names it, and
// counts each call per task.
type countingRole struct {
	name  string
	keyOf func(inventory.Host, provisioner.ServiceConfig) string

	mu      sync.Mutex
	drifted map[string]bool
	calls   map[string]int
}

func newCountingRole(name string, keyOf func(inventory.Host, provisioner.ServiceConfig) string) *countingRole {
	return &countingRole{name: name, keyOf: keyOf, drifted: map[string]bool{}, calls: map[string]int{}}
}

func (r *countingRole) count(call string, host inventory.Host, config provisioner.ServiceConfig) string {
	key := r.keyOf(host, config)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[call+" "+key]++
	return key
}

// total returns how often call ran across all tasks.
func (r *countingRole) total(call string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for key, count := range r.calls {
		if strings.HasPrefix(key, call+" ") {
			n += count
		}
	}
	return n
}

// most returns the highest count of call for one task.
func (r *countingRole) most(call string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for key, count := range r.calls {
		if strings.HasPrefix(key, call+" ") {
			n = max(n, count)
		}
	}
	return n
}

func (r *countingRole) GetName() string { return r.name }

func (r *countingRole) Detect(context.Context, inventory.Host) (*detect.ServiceState, error) {
	return &detect.ServiceState{Exists: true, Running: true}, nil
}

func (r *countingRole) DetectWithConfig(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) (*detect.ServiceState, error) {
	r.count("detect", host, config)
	return &detect.ServiceState{Exists: true, Running: true}, nil
}

func (r *countingRole) Render(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) (provisioner.RoleRender, error) {
	return testRoleRender{
		name: r.name + "|" + r.keyOf(host, config),
		host: host, config: config,
		inspect: r.InspectChanges, validate: r.Validate,
	}, nil
}

func (r *countingRole) InspectChanges(_ context.Context, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, error) {
	if len(tags) > 0 {
		r.count("check:"+tags[0], host, config)
		return provisioner.ChangeInspection{}, nil
	}
	key := r.count("check", host, config)
	r.mu.Lock()
	defer r.mu.Unlock()
	return provisioner.ChangeInspection{Changed: r.drifted[key]}, nil
}

func (r *countingRole) Provision(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	key := r.count("provision", host, config)
	provisioner.RecordMutation(host.Name, r.name)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drifted[key] = false
	return nil
}

func (r *countingRole) Deploy(ctx context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	return r.Provision(ctx, host, config)
}

func (r *countingRole) Validate(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	r.count("validate", host, config)
	return nil
}

func (r *countingRole) Initialize(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	r.count("initialize", host, config)
	return nil
}

func (r *countingRole) Cleanup(context.Context, inventory.Host, provisioner.ServiceConfig) error {
	return nil
}

// convergedReleaseFixture is the host convergence stage of the Redis fixture
// cluster (three hosts; a Sentinel-mode instance and a single instance) with
// counting roles for the node baseline, node tuning and Redis.
type convergedReleaseFixture struct {
	convergence           *releaseHostConvergence
	steps                 []releaseHostConvergenceStep
	baseline, tuning, kvs *countingRole
	log                   *redisReleaseLog
	logins                *nodeBaselineRun
	ctx                   context.Context
	survey                *convergeSurvey
	out                   *bytes.Buffer
}

func newConvergedReleaseFixture(t *testing.T) *convergedReleaseFixture {
	t.Helper()
	// Role names of their own keep this test's role runs out of other tests' survey marks.
	suffix := "-" + strings.ReplaceAll(t.Name(), "/", "-")
	byHost := func(host inventory.Host, _ provisioner.ServiceConfig) string { return host.Name }
	f := &convergedReleaseFixture{
		baseline: newCountingRole("baseline"+suffix, byHost),
		tuning:   newCountingRole("tuning"+suffix, byHost),
		kvs:      newCountingRole("redis"+suffix, redisConfigKey),
		log:      &redisReleaseLog{},
		logins:   &nodeBaselineRun{},
		out:      &bytes.Buffer{},
	}
	originalTask, originalNode := taskProvisioner, nodeHostProvisioners
	taskProvisioner = func(string, *ssh.Pool) (provisioner.Provisioner, error) { return f.kvs, nil }
	nodeHostProvisioners = func(*ssh.Pool) (provisioner.Provisioner, provisioner.Provisioner, error) {
		return f.baseline, f.tuning, nil
	}
	t.Cleanup(func() { taskProvisioner, nodeHostProvisioners = originalTask, originalNode })

	manifest := redisReleaseManifest()
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f.steps = planReleaseHostConvergence(plan, manifest)
	cmd := &cobra.Command{}
	cmd.SetOut(f.out)
	f.convergence = &releaseHostConvergence{
		cmd:         cmd,
		manifest:    manifest,
		runtimeData: map[string]any{},
		sharedEnv:   map[string]string{},
		redisOps:    &fakeRedisCluster{log: f.log, roles: map[string]string{"redis-a": "master", "redis-b": "slave", "redis-c": "slave"}},
		redisTiming: &redisGateTiming{Sync: 50 * time.Millisecond, Quorum: 50 * time.Millisecond, Failover: 50 * time.Millisecond, Interval: time.Millisecond},
		verifySSHFn: func(_ context.Context, hosts []string) error {
			sorted := slices.Clone(hosts)
			slices.Sort(sorted)
			f.logins.add("ssh-login:" + strings.Join(sorted, ","))
			return nil
		},
	}
	f.survey = newConvergeSurvey()
	f.ctx = withConvergeSurvey(context.Background(), f.survey)
	return f
}

// On a cluster that needs no change, a release asks every question of its
// host convergence stage once: the service states and role checks in the host
// survey, and the validation of every service when its stage starts. No step
// asks again, and nothing is provisioned. The gates still prove the hosts
// healthy.
func TestReleaseHostConvergenceOfAConvergedClusterAsksEachQuestionOnce(t *testing.T) {
	f := newConvergedReleaseFixture(t)
	questions := f.convergence.surveySteps(f.steps, nil, false, false)
	// Two node roles on each of three hosts, and seven Redis tasks.
	if len(questions) != 13 {
		t.Fatalf("survey has %d step(s), want 13", len(questions))
	}
	for _, finding := range f.survey.run(f.ctx, &bytes.Buffer{}, questions) {
		if finding.Verdict != surveyConverged {
			t.Fatalf("%s: %s (%v), want converged", finding.Label, finding.Verdict, finding.Err)
		}
	}
	surveyed := map[string]int{}
	for _, role := range []*countingRole{f.baseline, f.tuning, f.kvs} {
		for _, call := range []string{"detect", "check", "check:init"} {
			surveyed[role.name+" "+call] = role.total(call)
		}
	}

	if err := f.convergence.run(f.ctx, f.steps, false); err != nil {
		t.Fatalf("run: %v\n%s", err, f.out.String())
	}
	for _, role := range []*countingRole{f.baseline, f.tuning, f.kvs} {
		for _, call := range []string{"detect", "check", "check:init"} {
			if got := role.total(call); got != surveyed[role.name+" "+call] {
				t.Errorf("%s: %s ran %d time(s) in the stage after the survey ran it %d time(s); the stage must read the survey", role.name, call, got-surveyed[role.name+" "+call], surveyed[role.name+" "+call])
			}
			if got := role.most(call); got > 1 {
				t.Errorf("%s: %s ran %d times for one task, want once", role.name, call, got)
			}
		}
		for _, call := range []string{"provision", "initialize"} {
			if got := role.total(call); got != 0 {
				t.Errorf("%s: %s ran %d time(s) on a converged cluster, want none", role.name, call, got)
			}
		}
	}
	// Every Redis task is validated by its role, once; the node roles manage no service.
	if total, most := f.kvs.total("validate"), f.kvs.most("validate"); total != 7 || most != 1 {
		t.Errorf("redis validated %d time(s), at most %d per task, want each of the 7 tasks once", total, most)
	}
	if got := f.baseline.total("validate") + f.tuning.total("validate"); got != 0 {
		t.Errorf("the node roles validated %d time(s), want none", got)
	}
	if reused, asked := f.survey.stats(); asked != 0 || reused == 0 {
		t.Errorf("steps read %d answer(s) from the survey and asked %d themselves, want all read", reused, asked)
	}
	if want := []string{"ssh-login:redis-a,redis-b,redis-c"}; !slices.Equal(f.logins.events, want) {
		t.Errorf("login gates = %v, want one over every host: %v", f.logins.events, want)
	}
	quorums := f.log.snapshot()
	slices.Sort(quorums)
	if want := []string{"quorum:redis-a", "quorum:redis-b", "quorum:redis-c"}; !slices.Equal(quorums, want) {
		t.Errorf("Redis events = %v, want each Sentinel's quorum read once and nothing provisioned: %v", quorums, want)
	}
}

// A release names what differs before it changes anything and changes only
// that; every service is validated once, changed or not.
func TestReleaseHostConvergenceChangesOnlyWhatTheSurveyFoundDrifted(t *testing.T) {
	f := newConvergedReleaseFixture(t)
	f.kvs.drifted["platform/primary:redis-a"] = true
	f.tuning.drifted["redis-c"] = true
	findings := f.survey.run(f.ctx, &bytes.Buffer{}, f.convergence.surveySteps(f.steps, nil, false, false))
	var differing []string
	for _, finding := range findings {
		if finding.Verdict != surveyConverged {
			differing = append(differing, finding.Label+": "+string(finding.Verdict))
		}
	}
	slices.Sort(differing)
	if want := []string{"node tuning on redis-c: differs", "redis-platform on redis-a: differs"}; !slices.Equal(differing, want) {
		t.Fatalf("survey found %v, want %v", differing, want)
	}

	if err := f.convergence.run(f.ctx, f.steps, false); err != nil {
		t.Fatalf("run: %v\n%s", err, f.out.String())
	}
	if got := f.tuning.total("provision"); got != 1 || f.tuning.calls["provision redis-c"] != 1 {
		t.Errorf("node tuning provisioned %d time(s) (%v), want redis-c once", got, f.tuning.calls)
	}
	if got := f.kvs.total("provision"); got != 1 || f.kvs.calls["provision platform/primary:redis-a"] != 1 {
		t.Errorf("redis provisioned %d time(s) (%v), want the platform instance once", got, f.kvs.calls)
	}
	if total, most := f.kvs.total("validate"), f.kvs.most("validate"); total != 7 || most != 1 {
		t.Errorf("redis validated %d time(s), at most %d per task, want each of the 7 tasks once", total, most)
	}
	if f.baseline.total("provision") != 0 {
		t.Errorf("node baseline provisioned on a host where it matches: %v", f.baseline.calls)
	}
	// The wave a node role changed a host of is gated on all its hosts; the canary's wave afterwards.
	if want := []string{"ssh-login:redis-b,redis-c", "ssh-login:redis-a"}; !slices.Equal(f.logins.events, want) {
		t.Errorf("login gates = %v, want %v", f.logins.events, want)
	}
}

// A cancelled release starts no stage: each stage asks its questions first,
// and a cancelled command gets its cancellation back instead of hosts walked
// one by one on answers nobody read.
func TestReleaseHostConvergenceOfACancelledCommandStartsNoStage(t *testing.T) {
	f := newConvergedReleaseFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if err := f.convergence.run(ctx, f.steps, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("run of a cancelled command returned %v, want its cancellation", err)
	}
	for _, role := range []*countingRole{f.baseline, f.tuning, f.kvs} {
		for _, call := range []string{"detect", "check", "validate", "provision"} {
			if got := role.total(call); got != 0 {
				t.Errorf("%s: %s ran %d time(s) for a cancelled command", role.name, call, got)
			}
		}
	}
}

// fleetRole is a counting role whose deploys move the scripted fleet to the
// version they deploy.
type fleetRole struct {
	*countingRole
	fleet   *fakeFleet
	service string
}

func (r *fleetRole) Deploy(ctx context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	r.fleet.mu.Lock()
	r.fleet.versions[r.service+"@"+host.Name] = config.Version
	r.fleet.mu.Unlock()
	return r.countingRole.Deploy(ctx, host, config)
}

// The replica survey asks each replica of a release's services what its
// upgrade asks: the installed state, and, for a replica already on the
// release's artifact (a service the release carries forward), the role check.
// The upgrade of a carried-forward, converged replica then asks nothing and
// changes nothing; a replica on another artifact is deployed; and a deploy
// voids the answers of the other replicas of that service.
func TestReplicaSurveyAnswersTheUpgradeOfEachReplica(t *testing.T) {
	const target = "v0.3.17-rc1"
	fleet := installRollbackHarness(t, map[string]string{"foghorn@media-1": target, "foghorn@media-2": "v0.3.16"})
	role := &fleetRole{
		countingRole: newCountingRole("foghorn-"+t.Name(), func(host inventory.Host, _ provisioner.ServiceConfig) string { return host.Name }),
		fleet:        fleet,
		service:      "foghorn",
	}
	taskProvisioner = func(string, *ssh.Pool) (provisioner.Provisioner, error) { return role, nil }

	manifest := rollbackManifest()
	for _, name := range []string{"foghorn-eu", "foghorn-us"} {
		foghorn := manifest.Services[name]
		foghorn.Config = map[string]string{
			"DATABASE_URL":                       "postgres://db.invalid/" + strings.ReplaceAll(name, "-", "_"),
			"FOGHORN_BALANCER_CAPABILITY_SECRET": "capability",
			"FOGHORN_STATE_ENCRYPTION_KEY":       "state",
		}
		manifest.Services[name] = foghorn
	}
	rc := rollbackCluster(t, manifest, target)
	release := rollbackRelease(target)
	info, err := release.GetServiceInfo("foghorn")
	if err != nil {
		t.Fatal(err)
	}
	runtimeData := map[string]any{"service_token": "service-token", "system_tenant_id": "system-tenant"}
	survey := newConvergeSurvey()
	ctx := withConvergeSurvey(context.Background(), survey)

	steps := releaseUpgradeSurveySteps(rc, nil, release, []string{"foghorn-eu", "foghorn-us"}, runtimeData, false)
	if len(steps) != 2 {
		t.Fatalf("survey has %d step(s), want one per replica", len(steps))
	}
	findings := survey.run(ctx, &bytes.Buffer{}, steps)
	if findings[0].Verdict != surveyConverged || findings[0].Err != nil {
		t.Fatalf("carried-forward replica: %s (%v), want converged", findings[0].Verdict, findings[0].Err)
	}
	if findings[1].Verdict != surveyUpgrade || !strings.Contains(findings[1].Detail, "v0.3.16 -> ") {
		t.Fatalf("replica on the previous release: %s %q (%v), want it named as not on the release's artifact", findings[1].Verdict, findings[1].Detail, findings[1].Err)
	}
	if stale := survey.unanswered(ctx, steps); len(stale) != 0 {
		t.Fatalf("unanswered right after the survey = %v, want none", surveyStepHosts(stale))
	}
	if got := role.total("check"); got != 1 || role.calls["check media-1"] != 1 {
		t.Fatalf("role checks = %v, want one, of the replica already on the artifact", role.calls)
	}

	upgrade := func(service, host string) upgradeResult {
		t.Helper()
		var result upgradeResult
		synctest.Test(t, func(t *testing.T) {
			cmd := newClusterUpgradeCmd()
			out := rollbackCommand(cmd)
			var upgradeErr error
			result, upgradeErr = upgradeServiceOnHost(ctx, cmd, rc, nil, manifest, manifest.Hosts[host], service, "foghorn", info, runtimeData, false, false, false, true)
			if upgradeErr != nil {
				t.Fatalf("upgrade %s: %v\n%s", service, upgradeErr, out)
			}
		})
		return result
	}

	detected := len(fleet.detected)
	if result := upgrade("foghorn-eu", "media-1"); result.changed {
		t.Error("the carried-forward, converged replica was changed")
	}
	if len(fleet.detected) != detected || role.total("check") != 1 || role.total("provision") != 0 {
		t.Errorf("the upgrade of a surveyed converged replica asked again or ran its role: detects %d -> %d, calls %v", detected, len(fleet.detected), role.calls)
	}

	if result := upgrade("foghorn-us", "media-2"); !result.changed {
		t.Error("the replica on the previous release was not deployed")
	}
	if got := fleet.versions["foghorn@media-2"]; got != target {
		t.Errorf("media-2 runs %s after its upgrade, want %s", got, target)
	}
	// The deploy changed a foghorn replica: no answer about foghorn holds any more.
	if stale := survey.unanswered(ctx, steps); len(stale) != 2 {
		t.Errorf("unanswered after a deploy = %v, want both replicas", surveyStepHosts(stale))
	}
}
