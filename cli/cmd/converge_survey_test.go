package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// surveyRole is a role whose hosts the test declares converged, drifted,
// stopped or absent. It counts every question and role run per host, names
// its questions the way a role provisioner does, and records a role run in
// the mutation log the way one does.
type surveyRole struct {
	name string

	mu          sync.Mutex
	absent      map[string]bool
	stopped     map[string]bool
	drifted     map[string]bool
	initDrift   map[string]bool
	checkErr    map[string]error
	validateErr map[string]error
	render      map[string]string
	calls       map[string]int
}

func newSurveyRole(name string) *surveyRole {
	return &surveyRole{
		name:   name,
		absent: map[string]bool{}, stopped: map[string]bool{}, drifted: map[string]bool{}, initDrift: map[string]bool{},
		checkErr: map[string]error{}, validateErr: map[string]error{}, render: map[string]string{}, calls: map[string]int{},
	}
}

func (r *surveyRole) count(call, host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[call+":"+host]++
}

func (r *surveyRole) n(call, host string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[call+":"+host]
}

func (r *surveyRole) GetName() string { return r.name }

func (r *surveyRole) Detect(_ context.Context, host inventory.Host) (*detect.ServiceState, error) {
	r.count("detect", host.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	return &detect.ServiceState{Exists: !r.absent[host.Name], Running: !r.absent[host.Name] && !r.stopped[host.Name]}, nil
}

func (r *surveyRole) Render(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) (provisioner.RoleRender, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return testRoleRender{
		name: fmt.Sprintf("%s|%s|%s", r.name, host.Name, r.render[host.Name]),
		host: host, config: config,
		inspect: r.InspectChanges, diff: r.CheckDiff, validate: r.Validate,
	}, nil
}

// testRoleRender is a render of a test role: it is named by what the role
// rendered when it was made, and its runs are the role's own.
type testRoleRender struct {
	name     string
	host     inventory.Host
	config   provisioner.ServiceConfig
	inspect  func(context.Context, inventory.Host, provisioner.ServiceConfig, []string) (provisioner.ChangeInspection, error)
	diff     func(context.Context, inventory.Host, provisioner.ServiceConfig) error
	validate func(context.Context, inventory.Host, provisioner.ServiceConfig) error
}

func (r testRoleRender) Key(tags []string) (string, error) {
	return r.name + "|" + strings.Join(tags, ","), nil
}

func (r testRoleRender) InspectChanges(ctx context.Context, tags []string) (provisioner.ChangeInspection, error) {
	return r.inspect(ctx, r.host, r.config, tags)
}

func (r testRoleRender) CheckDiff(ctx context.Context) error {
	if r.diff == nil {
		return nil
	}
	return r.diff(ctx, r.host, r.config)
}

func (r testRoleRender) Validate(ctx context.Context) error {
	return r.validate(ctx, r.host, r.config)
}

func (r *surveyRole) InspectChanges(_ context.Context, host inventory.Host, _ provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, error) {
	if len(tags) > 0 {
		r.count("check:"+tags[0], host.Name)
		r.mu.Lock()
		defer r.mu.Unlock()
		return provisioner.ChangeInspection{Changed: r.initDrift[host.Name]}, nil
	}
	r.count("check", host.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkErr[host.Name]; err != nil {
		return provisioner.ChangeInspection{Changed: true}, err
	}
	if r.drifted[host.Name] {
		return provisioner.ChangeInspection{Changed: true, Tasks: []string{"Render " + r.name + " config"}}, nil
	}
	return provisioner.ChangeInspection{}, nil
}

// CheckDiff prints a preview the way a role run does: to the writer the
// caller routed playbook output to.
func (r *surveyRole) CheckDiff(ctx context.Context, host inventory.Host, _ provisioner.ServiceConfig) error {
	r.count("diff", host.Name)
	r.mu.Lock()
	err := r.checkErr[host.Name]
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if w := ansiblerun.OutputWriter(ctx); w != nil {
		fmt.Fprintf(w, "--- before: /etc/frameworks/%s.env\n+++ after\n+LOG_LEVEL=debug\n", r.name)
	}
	return nil
}

func (r *surveyRole) Provision(_ context.Context, host inventory.Host, _ provisioner.ServiceConfig) error {
	r.count("provision", host.Name)
	provisioner.RecordMutation(host.Name, r.name)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.absent[host.Name], r.stopped[host.Name], r.drifted[host.Name] = false, false, false
	return nil
}

func (r *surveyRole) Deploy(ctx context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	return r.Provision(ctx, host, config)
}

func (r *surveyRole) Validate(_ context.Context, host inventory.Host, _ provisioner.ServiceConfig) error {
	r.count("validate", host.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.validateErr[host.Name]
}

func (r *surveyRole) Initialize(_ context.Context, host inventory.Host, _ provisioner.ServiceConfig) error {
	r.count("initialize", host.Name)
	provisioner.RecordMutation(host.Name, r.name)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initDrift[host.Name] = false
	return nil
}

func (r *surveyRole) Cleanup(context.Context, inventory.Host, provisioner.ServiceConfig) error {
	return nil
}

// surveyFixture is a Redis instance task the tests provision on any host name:
// the role under test is the fake, so only the host differs between steps.
type surveyFixture struct {
	t        *testing.T
	role     *surveyRole
	manifest *inventory.Manifest
	task     *orchestrator.Task
	survey   *convergeSurvey
	ctx      context.Context
}

func newSurveyFixture(t *testing.T) *surveyFixture {
	t.Helper()
	// A name of its own keeps this test's role runs out of other tests' marks.
	role := newSurveyRole("survey-" + strings.ReplaceAll(t.Name(), "/", "-"))
	original := taskProvisioner
	taskProvisioner = func(string, *ssh.Pool) (provisioner.Provisioner, error) { return role, nil }
	t.Cleanup(func() { taskProvisioner = original })
	survey := newConvergeSurvey()
	return &surveyFixture{
		t:    t,
		role: role,
		manifest: &inventory.Manifest{Infrastructure: inventory.InfrastructureConfig{Redis: &inventory.RedisConfig{
			Enabled:   true,
			Mode:      "docker",
			Instances: []inventory.RedisInstance{{Name: "foghorn", Host: "media-1", Port: 6380}},
		}}},
		task:   &orchestrator.Task{Name: "redis-foghorn", Type: "redis", ServiceID: "redis", InstanceID: "foghorn", Host: "media-1", Phase: orchestrator.PhaseInfrastructure},
		survey: survey,
		ctx:    withConvergeSurvey(context.Background(), survey),
	}
}

func (f *surveyFixture) step(host string) surveyStep {
	f.t.Helper()
	prov, config, err := renderProvisionTask(f.task, nil, f.manifest, false, map[string]any{}, "", nil, nil, nil)
	if err != nil {
		f.t.Fatalf("render: %v", err)
	}
	return roleSurveyStep("redis on "+host, prov, inventory.Host{Name: host}, config, roleSurveyQuestions{State: true, Validate: true, Init: true})
}

func (f *surveyFixture) surveyHosts(hosts ...string) []surveyFinding {
	f.t.Helper()
	steps := make([]surveyStep, 0, len(hosts))
	for _, host := range hosts {
		steps = append(steps, f.step(host))
	}
	return f.survey.run(f.ctx, &bytes.Buffer{}, steps)
}

func (f *surveyFixture) provision(host string) *taskProvisionOutcome {
	f.t.Helper()
	outcome, err := provisionTask(f.ctx, f.task, inventory.Host{Name: host}, nil, f.manifest, false, false, map[string]any{}, "", nil, nil, nil, nil)
	if err != nil {
		f.t.Fatalf("provisionTask on %s: %v", host, err)
	}
	return outcome
}

func (f *surveyFixture) wantCalls(host string, want map[string]int) {
	f.t.Helper()
	for _, call := range []string{"detect", "check", "check:init", "provision", "validate", "initialize"} {
		if got := f.role.n(call, host); got != want[call] {
			f.t.Errorf("%s on %s ran %d time(s), want %d", call, host, got, want[call])
		}
	}
}

// On a cluster that needs no change every question a step asks (the service
// state, the role check, the role's validation, the init check) is asked
// once, by the survey, and each step then runs nothing itself.
func TestSurveyedConvergedStepsAskNothingAgain(t *testing.T) {
	f := newSurveyFixture(t)
	hosts := []string{"media-1", "media-2", "media-3"}
	for _, finding := range f.surveyHosts(hosts...) {
		if finding.Verdict != surveyConverged || finding.Err != nil {
			t.Fatalf("%s: verdict %q err %v, want converged", finding.Label, finding.Verdict, finding.Err)
		}
	}
	for _, host := range hosts {
		if outcome := f.provision(host); outcome.changed || !outcome.running {
			t.Errorf("%s: outcome changed=%v running=%v, want an unchanged running service", host, outcome.changed, outcome.running)
		}
		f.wantCalls(host, map[string]int{"detect": 1, "check": 1, "check:init": 1, "validate": 1})
	}
	if reused, asked := f.survey.stats(); reused != 6 || asked != 0 {
		t.Errorf("steps read %d answer(s) from the survey and asked %d themselves, want 6 and 0", reused, asked)
	}
}

// Whether a service runs can change without anyone changing the host, so that
// answer stands for minutes at most: a service that stopped after the survey
// is found stopped by its step, and restored.
func TestSurveyedServiceThatStoppedIsRestoredByItsStep(t *testing.T) {
	f := newSurveyFixture(t)
	f.surveyHosts("media-1")
	f.role.mu.Lock()
	f.role.stopped["media-1"] = true
	f.role.mu.Unlock()
	asked := time.Now()
	f.survey.now = func() time.Time { return asked.Add(surveyLivenessMaxAge + time.Second) }
	if outcome := f.provision("media-1"); !outcome.changed || !outcome.running {
		t.Fatalf("outcome changed=%v running=%v, want the stopped service restored", outcome.changed, outcome.running)
	}
	if got := f.role.n("provision", "media-1"); got != 1 {
		t.Errorf("the role ran %d time(s), want once to restore the service", got)
	}
}

// A validation that failed is not an answer: the step runs the role's
// validation itself and fails on it.
func TestSurveyedValidationFailureFailsTheStep(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.mu.Lock()
	f.role.validateErr["media-1"] = errors.New("PING via redis-cli failed")
	f.role.mu.Unlock()
	f.surveyHosts("media-1")
	_, err := provisionTask(f.ctx, f.task, inventory.Host{Name: "media-1"}, nil, f.manifest, false, false, map[string]any{}, "", nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "PING via redis-cli failed") {
		t.Fatalf("provisionTask error = %v, want the validation failure", err)
	}
}

// The survey names what differs before anything changes, and the drifted step
// converges on that answer without asking again.
func TestSurveyedDriftConvergesWithoutASecondCheck(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.drifted["media-2"] = true
	f.role.stopped["media-3"] = true
	f.role.absent["media-4"] = true
	findings := f.surveyHosts("media-1", "media-2", "media-3", "media-4")
	want := []surveyVerdict{surveyConverged, surveyDiffers, surveyRestore, surveyInstall}
	for i, finding := range findings {
		if finding.Verdict != want[i] {
			t.Errorf("%s: verdict %q, want %q", finding.Label, finding.Verdict, want[i])
		}
	}
	if got := findings[1].Tasks; len(got) != 1 || !strings.Contains(got[0], "Render") {
		t.Errorf("drifted host tasks = %v, want the changing task named", got)
	}
	var summary bytes.Buffer
	writeSurveyFindings(&summary, findings, 3*time.Second)
	for _, line := range []string{
		"4 step(s) on 4 host(s) surveyed in 3s: 1 converged, 3 to change or check again",
		"redis on media-2: differs",
		"redis on media-3: installed but not running",
		"redis on media-4: not installed",
	} {
		if !strings.Contains(summary.String(), line) {
			t.Errorf("summary lacks %q:\n%s", line, summary.String())
		}
	}

	if outcome := f.provision("media-2"); !outcome.changed {
		t.Error("the drifted host was not provisioned")
	}
	// The survey's check stands; the role validates what it changed, the init
	// state is checked once it has, and the state is read again after it.
	f.wantCalls("media-2", map[string]int{"detect": 2, "check": 1, "check:init": 1, "provision": 1, "validate": 1})
}

// A service whose files match can still lack what its init tag creates (a
// database, a role, a topic). The survey names that, and the step runs the
// role's initialization and asks nothing again before it.
func TestSurveyedInitDriftRunsOnlyInitialization(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.initDrift["media-1"] = true
	findings := f.surveyHosts("media-1")
	if findings[0].Verdict != surveyDiffers || findings[0].Detail != "initialization" {
		t.Fatalf("finding = %q (%q), want differs in initialization", findings[0].Verdict, findings[0].Detail)
	}
	if outcome := f.provision("media-1"); !outcome.changed {
		t.Error("the step did not report the initialization as a change")
	}
	// The state is read again after the initialization; no check or validation runs twice.
	f.wantCalls("media-1", map[string]int{"detect": 2, "check": 1, "check:init": 1, "validate": 1, "initialize": 1})
}

// A role run voids the survey's answers for that role on every host: a node
// of a clustered service can report differently once another node changed.
// The next step asks for itself, as it does without a survey.
func TestSurveyAnswerIsVoidAfterARunOfItsRole(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.drifted["media-1"] = true
	f.surveyHosts("media-1", "media-2")
	f.provision("media-1")
	f.provision("media-2")
	f.wantCalls("media-2", map[string]int{"detect": 3, "check": 2, "check:init": 2, "validate": 2})
}

// Roles on one host share files, packages and directories, so any change to a
// host voids every answer about that host, whatever made it: another role, a
// bootstrap, a failover. A change to another host through another role leaves
// the answers standing.
func TestSurveyAnswerIsVoidAfterAnyChangeToItsHost(t *testing.T) {
	f := newSurveyFixture(t)
	f.surveyHosts("survey-host-1", "survey-host-2")
	provisioner.RecordMutation("survey-host-9", "some-other-role")
	provisioner.RecordMutation("survey-host-2", "some-other-role")
	f.provision("survey-host-1")
	f.provision("survey-host-2")
	f.wantCalls("survey-host-1", map[string]int{"detect": 1, "check": 1, "check:init": 1, "validate": 1})
	f.wantCalls("survey-host-2", map[string]int{"detect": 3, "check": 2, "check:init": 2, "validate": 2})
}

// A question the survey could not get answered is not an answer: the step
// asks again and gets the error, or the result, for itself.
func TestSurveyFailedQuestionIsNoAnswer(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.checkErr["media-1"] = errors.New("UNREACHABLE! ssh: connect to host timed out\nfatal")
	findings := f.surveyHosts("media-1")
	if findings[0].Verdict != surveyUnknown || findings[0].Err == nil {
		t.Fatalf("finding = %q err %v, want not established with the error", findings[0].Verdict, findings[0].Err)
	}
	var summary bytes.Buffer
	writeSurveyFindings(&summary, findings, time.Second)
	if want := "redis on media-1: not established; its step checks it again (provision precheck: UNREACHABLE! ssh: connect to host timed out)"; !strings.Contains(summary.String(), "its step checks it again") || !strings.Contains(summary.String(), "UNREACHABLE") {
		t.Errorf("summary = %q, want like %q", summary.String(), want)
	}

	f.role.mu.Lock()
	delete(f.role.checkErr, "media-1")
	f.role.mu.Unlock()
	// The survey's state answer stands; the step asks the check, validates,
	// asks the init check, and reads the state again after its validation.
	f.provision("media-1")
	f.wantCalls("media-1", map[string]int{"detect": 2, "check": 2, "check:init": 1, "validate": 1})
}

// An answer stands only for the render it was asked about and only for a
// bounded time: a step that renders different role variables, or runs after
// the answer aged out, asks for itself.
func TestSurveyAnswerHoldsOnlyForItsRenderAndAge(t *testing.T) {
	f := newSurveyFixture(t)
	f.surveyHosts("media-1", "media-2")

	f.role.mu.Lock()
	f.role.render["media-1"] = "another seed peer list"
	f.role.mu.Unlock()
	// The step asks everything itself, as without a survey: state, check,
	// validation, init check, and the state again after its validation.
	f.provision("media-1")
	f.wantCalls("media-1", map[string]int{"detect": 3, "check": 2, "check:init": 2, "validate": 2})

	asked := time.Now()
	f.survey.now = func() time.Time { return asked.Add(surveyAnswerMaxAge + time.Second) }
	f.provision("media-2")
	f.wantCalls("media-2", map[string]int{"detect": 3, "check": 2, "check:init": 2, "validate": 2})
}

// A dry run prints the role's check-and-diff preview of every replica it
// would change. The survey runs those previews with everything else and the
// dry run prints what they printed; a preview that failed is run, and
// reported, by the dry run itself.
func TestSurveyKeepsTheDryRunPreviewOfAReplicaItWouldChange(t *testing.T) {
	f := newSurveyFixture(t)
	prov, config, err := renderProvisionTask(f.task, nil, f.manifest, false, map[string]any{}, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	host := inventory.Host{Name: "media-1"}
	if _, held := f.survey.diff(f.ctx, prov, host, config); held {
		t.Fatal("a preview nobody asked for is held")
	}
	askDiff := func(host inventory.Host) {
		t.Helper()
		q, ok := f.survey.question(f.ctx, prov, host, config)
		if !ok {
			t.Fatalf("the role could not be rendered for %s", host.Name)
		}
		q.askDiff(f.ctx)
	}
	askDiff(host)
	printed, held := f.survey.diff(f.ctx, prov, host, config)
	if !held || !strings.Contains(printed, "+LOG_LEVEL=debug") {
		t.Fatalf("preview held=%v printed=%q, want the role's diff", held, printed)
	}
	if got := f.role.n("diff", "media-1"); got != 1 {
		t.Fatalf("preview ran %d times, want once", got)
	}

	// A role run on any host voids it, like every other answer.
	provisioner.RecordMutation("media-9", f.role.name)
	if _, held = f.survey.diff(f.ctx, prov, host, config); held {
		t.Error("a preview from before a run of its role is still held")
	}

	failing := inventory.Host{Name: "media-2"}
	f.role.checkErr["media-2"] = errors.New("fatal: [media-2]: UNREACHABLE!")
	askDiff(failing)
	if _, held = f.survey.diff(f.ctx, prov, failing, config); held {
		t.Error("a failed preview is held as if it had printed nothing")
	}
}

// A stage that starts late in a release must not fall back to asking host by
// host: the answers that no longer hold are asked again together, and only
// those.
func TestSurveyAsksAgainOnlyWhatNoLongerHolds(t *testing.T) {
	f := newSurveyFixture(t)
	f.role.drifted["media-3"] = true
	f.role.absent["media-4"] = true
	hosts := []string{"media-1", "media-2", "media-3", "media-4"}
	steps := make([]surveyStep, 0, len(hosts))
	for _, host := range hosts {
		steps = append(steps, f.step(host))
	}
	f.survey.run(f.ctx, &bytes.Buffer{}, steps)
	if stale := f.survey.unanswered(f.ctx, steps); len(stale) != 0 {
		t.Fatalf("%d step(s) count as unanswered right after the survey, want none: a drifted or absent service is answered too", len(stale))
	}

	// A host-level role changed media-2: only its answers are void.
	provisioner.RecordMutation("media-2", "node-tuning")
	stale := f.survey.unanswered(f.ctx, steps)
	if len(stale) != 1 || stale[0].Host != "media-2" {
		t.Fatalf("unanswered = %v, want media-2 alone", surveyStepHosts(stale))
	}
	f.survey.run(f.ctx, &bytes.Buffer{}, stale)
	if stale = f.survey.unanswered(f.ctx, steps); len(stale) != 0 {
		t.Fatalf("unanswered after asking again = %v, want none", surveyStepHosts(stale))
	}
	f.wantCalls("media-1", map[string]int{"detect": 1, "check": 1, "check:init": 1, "validate": 1})
	f.wantCalls("media-2", map[string]int{"detect": 2, "check": 2, "check:init": 2, "validate": 2})

	// A stage that starts later asks every service again whether it runs and
	// validates, and no role check: those answers still hold.
	asked := time.Now()
	f.survey.now = func() time.Time { return asked.Add(surveyLivenessRefreshAge + time.Second) }
	if stale = f.survey.unanswered(f.ctx, steps); len(stale) != len(steps) {
		t.Fatalf("unanswered once the liveness answers are due = %v, want every step", surveyStepHosts(stale))
	}
	f.survey.run(f.ctx, &bytes.Buffer{}, stale)
	if stale = f.survey.unanswered(f.ctx, steps); len(stale) != 0 {
		t.Fatalf("unanswered after asking again = %v, want none", surveyStepHosts(stale))
	}
	f.wantCalls("media-1", map[string]int{"detect": 2, "check": 1, "check:init": 1, "validate": 2})

	// Answers that aged out are all asked again.
	f.survey.now = func() time.Time { return asked.Add(surveyAnswerMaxAge + time.Minute) }
	if stale = f.survey.unanswered(f.ctx, steps); len(stale) != len(steps) {
		t.Fatalf("unanswered after the answers aged out = %v, want every step", surveyStepHosts(stale))
	}
}

func surveyStepHosts(steps []surveyStep) []string {
	hosts := make([]string, 0, len(steps))
	for _, step := range steps {
		hosts = append(hosts, step.Host)
	}
	return hosts
}

// The survey asks hosts side by side but never more than surveyPerHost
// questions of one host, or surveyConcurrency in total.
func TestSurveyBoundsConcurrentQuestions(t *testing.T) {
	var (
		mu                 sync.Mutex
		running, maxTotal  int
		perHost, maxOnHost = map[string]int{}, map[string]int{}
	)
	var steps []surveyStep
	for h := range 6 {
		host := fmt.Sprintf("host-%d", h)
		for q := range 10 {
			steps = append(steps, surveyStep{Label: fmt.Sprintf("q%d on %s", q, host), Host: host, ask: func(context.Context, *convergeSurvey) surveyFinding {
				mu.Lock()
				running++
				perHost[host]++
				maxTotal = max(maxTotal, running)
				maxOnHost[host] = max(maxOnHost[host], perHost[host])
				mu.Unlock()
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				running--
				perHost[host]--
				mu.Unlock()
				return surveyFinding{Verdict: surveyConverged}
			}})
		}
	}
	findings := newConvergeSurvey().run(context.Background(), &bytes.Buffer{}, steps)
	for i, finding := range findings {
		if finding.Verdict != surveyConverged || finding.Label != steps[i].Label {
			t.Fatalf("finding %d = %q %q, want the step's own converged finding in step order", i, finding.Label, finding.Verdict)
		}
	}
	if maxTotal > surveyConcurrency {
		t.Errorf("%d questions ran at once, limit %d", maxTotal, surveyConcurrency)
	}
	if maxTotal < 2 {
		t.Errorf("questions ran one at a time; the survey must ask hosts side by side")
	}
	for host, n := range maxOnHost {
		if n > surveyPerHost {
			t.Errorf("%d questions ran at once on %s, limit %d", n, host, surveyPerHost)
		}
	}
}

// A command cancelled while a survey runs must stop: the survey reports the
// cancellation, so its caller starts no step on answers that were never read.
func TestSurveyOfACancelledCommandReportsTheCancellation(t *testing.T) {
	f := newSurveyFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	err := surveyCluster(ctx, &bytes.Buffer{}, "Host survey", []surveyStep{f.step("media-1"), f.step("media-2")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("surveyCluster of a cancelled command returned %v, want its cancellation", err)
	}
	if got := f.role.n("detect", "media-1") + f.role.n("check", "media-1"); got != 0 {
		t.Errorf("a cancelled survey still asked %d question(s)", got)
	}
}

// blockedDetector never answers until its context ends, like a remote command
// that hangs on an established SSH session.
type blockedDetector struct{}

func (blockedDetector) Detect(ctx context.Context, _ string) (*detect.ServiceState, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Reading a replica's installed state is several SSH commands with no bound
// of their own. The survey bounds the read, so one host that never answers
// cannot hold up the release; the upgrade then reads the state itself.
func TestSurveyBoundsTheReadOfAReplicaState(t *testing.T) {
	previousDetector, previousTimeout := newServiceDetectorFn, surveyReplicaStateTimeout
	t.Cleanup(func() { newServiceDetectorFn, surveyReplicaStateTimeout = previousDetector, previousTimeout })
	newServiceDetectorFn = func(*ssh.Pool, inventory.Host) serviceDetector { return blockedDetector{} }
	surveyReplicaStateTimeout = 20 * time.Millisecond

	survey := newConvergeSurvey()
	done := make(chan error, 1)
	go func() {
		_, err := survey.askServiceState(context.Background(), nil, inventory.Host{Name: "core-1"}, "bridge")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v, want the read to time out", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read of a replica state that never answers did not return")
	}
	if _, held := survey.stateByKey(surveyServiceStateKey("core-1", "bridge"), "core-1", "bridge", surveyLivenessMaxAge); held {
		t.Error("a read that timed out left an answer")
	}
}
