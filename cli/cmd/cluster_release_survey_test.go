package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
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

func (r *countingRole) InspectionKey(_ context.Context, host inventory.Host, config provisioner.ServiceConfig, tags []string) (string, error) {
	return fmt.Sprintf("%s|%s|%s", r.name, r.keyOf(host, config), strings.Join(tags, ",")), nil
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

// On a cluster that needs no change, a release asks every step's questions
// once, in the survey, and its host convergence stage then runs no role: no
// check, no validation, no provision. The gates still prove the hosts healthy,
// once and together.
func TestReleaseHostConvergenceOfAConvergedClusterRunsNoRoleAfterTheSurvey(t *testing.T) {
	f := newConvergedReleaseFixture(t)
	questions := f.convergence.surveySteps(f.steps, nil, false)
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
		for _, call := range []string{"provision", "validate", "initialize"} {
			if got := role.total(call); got != 0 {
				t.Errorf("%s: %s ran %d time(s) on a converged cluster, want none", role.name, call, got)
			}
		}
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

// A release names what differs before it changes anything, changes only that,
// and validates only that.
func TestReleaseHostConvergenceChangesOnlyWhatTheSurveyFoundDrifted(t *testing.T) {
	f := newConvergedReleaseFixture(t)
	f.kvs.drifted["platform/primary:redis-a"] = true
	f.tuning.drifted["redis-c"] = true
	findings := f.survey.run(f.ctx, &bytes.Buffer{}, f.convergence.surveySteps(f.steps, nil, false))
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
	if got := f.kvs.total("validate"); got != 1 {
		t.Errorf("redis validated %d task(s), want the changed one only", got)
	}
	if f.baseline.total("provision") != 0 {
		t.Errorf("node baseline provisioned on a host where it matches: %v", f.baseline.calls)
	}
	// The host a node role changed is gated in its wave; the others together afterwards.
	if want := []string{"ssh-login:redis-c", "ssh-login:redis-a,redis-b"}; !slices.Equal(f.logins.events, want) {
		t.Errorf("login gates = %v, want %v", f.logins.events, want)
	}
}
