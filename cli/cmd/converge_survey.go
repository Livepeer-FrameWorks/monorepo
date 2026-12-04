package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

// A cluster survey asks, for every step a command is about to walk, the
// questions the step itself asks: is the service installed and running, would
// its role change the host, and does the role's validation pass. The steps
// walk hosts in an order that keeps the cluster serving, so asked one step at
// a time those questions decide how long a command takes on a cluster that
// needs no change. The survey asks them for many steps at once, and each step
// then reads its answer instead of asking again. It asks nothing a step does
// not ask, and it leaves nothing out that a step asks.
//
// An answer is reused only while it still describes the host:
//
//   - it was asked about the render the step makes: one render of the role's
//     playbook, tags and variables both names the answer and ran the question
//     (provisioner.RoleRender);
//   - since the question was asked, this command changed nothing on that host
//     and nothing through that role on any host
//     (provisioner.CurrentMutationMark);
//   - a role check or a check-and-diff preview is younger than
//     surveyAnswerMaxAge, and a service state or a validation, which describe
//     a running process, is younger than surveyLivenessMaxAge.
//
// A step whose answer is missing or no longer holds asks for itself, exactly
// as it does without a survey. A failed question is not an answer.
type convergeSurvey struct {
	mu          sync.Mutex
	inspections map[string]surveyedInspection
	states      map[string]surveyedState
	validations map[string]surveyedAnswer
	diffs       map[string]surveyedDiff
	// completedMigrations holds the required data migrations a gate of this
	// command read as completed (datamigrate_states.go).
	completedMigrations map[string]surveyedMigration
	// passedGates holds, by gate, what each read-only gate that passed wrote
	// (surveyGateOnce).
	passedGates map[string]surveyedGate
	reused      int
	asked       int
	// now replaces the clock in tests.
	now func() time.Time
}

// surveyedAnswer is when an answer was read and what the mutation log said
// before its question started.
type surveyedAnswer struct {
	mark provisioner.MutationMark
	at   time.Time
}

type surveyedInspection struct {
	surveyedAnswer
	inspection provisioner.ChangeInspection
}

type surveyedState struct {
	surveyedAnswer
	state *detect.ServiceState
}

type surveyedDiff struct {
	surveyedAnswer
	printed string
}

type surveyedGate struct {
	written string
	at      time.Time
}

type surveyedMigration struct {
	live datamigrate.LiveStatus
	// mutations is the command's mutation count when the state was read.
	mutations uint64
	at        time.Time
}

const (
	// surveyAnswerMaxAge bounds how long an answer about a host's files stands
	// in for asking again. Nothing tells the survey about a change it did not
	// make (another operator), so an answer ages out instead.
	surveyAnswerMaxAge = 15 * time.Minute
	// surveyLivenessMaxAge bounds how long an answer about a running service
	// (its state, its role's validation) stands in for asking again. A service
	// can stop without anyone changing its host, so these answers are asked
	// when the stage that reads them starts, and stand for that stage only.
	surveyLivenessMaxAge = 2 * time.Minute
	// surveyLivenessRefreshAge is the age past which a stage that starts asks
	// a liveness answer again, so no step finds it aged out while the stage
	// walks its hosts.
	surveyLivenessRefreshAge = 30 * time.Second
	// surveyConcurrency bounds the questions asked at once from the operator's
	// machine; a role check is an ansible-playbook process.
	surveyConcurrency = 16
	// surveyPerHost bounds the questions asked of one host at once, well under
	// sshd's default MaxStartups and MaxSessions.
	surveyPerHost = 4
	// surveyProgressInterval is how often a running survey reports its count.
	surveyProgressInterval = 15 * time.Second
)

// surveyReplicaStateTimeout bounds one read of a service replica's installed
// state, which is several SSH commands with no bound of their own.
var surveyReplicaStateTimeout = 2 * time.Minute

const (
	// surveyDetectTag, surveyValidateTag and surveyDiffTag key a render's
	// service-state answer, validation and check-and-diff preview apart from
	// its role checks.
	surveyDetectTag   = "\x00detect"
	surveyValidateTag = "\x00validate"
	surveyDiffTag     = "\x00diff"
)

func newConvergeSurvey() *convergeSurvey {
	return &convergeSurvey{
		inspections: map[string]surveyedInspection{},
		states:      map[string]surveyedState{},
		validations: map[string]surveyedAnswer{},
		diffs:       map[string]surveyedDiff{},
		now:         time.Now,
	}
}

type convergeSurveyKey struct{}

func withConvergeSurvey(ctx context.Context, survey *convergeSurvey) context.Context {
	if survey == nil {
		return ctx
	}
	return context.WithValue(ctx, convergeSurveyKey{}, survey)
}

func convergeSurveyFrom(ctx context.Context) *convergeSurvey {
	if ctx == nil {
		return nil
	}
	survey, _ := ctx.Value(convergeSurveyKey{}).(*convergeSurvey) //nolint:errcheck // a context without a survey yields nil
	return survey
}

// surveyServiceStateKey keys the installed state of a platform service
// replica, which is read by deploy name alone.
func surveyServiceStateKey(hostName, deployName string) string {
	return "service-state\x00" + hostName + "\x00" + deployName
}

// holds reports whether an answer read at answer.at still describes hostName
// for provisionerName. The caller holds s.mu or reads s.now only.
func (s *convergeSurvey) holds(answer surveyedAnswer, hostName, provisionerName string, maxAge time.Duration) bool {
	return answer.mark == provisioner.CurrentMutationMark(hostName, provisionerName) && s.now().Sub(answer.at) < maxAge
}

// surveyQuestion is one render of a role for one host, looked up in a survey
// or put to the host. Every answer it keeps is keyed by the render that asked.
type surveyQuestion struct {
	survey *convergeSurvey
	prov   provisioner.Provisioner
	host   inventory.Host
	config provisioner.ServiceConfig
	render provisioner.RoleRender
}

// surveyable reports whether a role's answers can be kept: a role that cannot
// be rendered apart from a run is asked by its step alone.
func surveyable(prov provisioner.Provisioner) bool {
	_, ok := prov.(provisioner.RoleRenderer)
	return ok
}

// question renders prov for host once. It reports false for a role that
// cannot be rendered apart from a run, or whose render failed; the step
// reports that error where the operator expects it.
func (s *convergeSurvey) question(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (surveyQuestion, bool) {
	renderer, ok := prov.(provisioner.RoleRenderer)
	if !ok {
		return surveyQuestion{}, false
	}
	render, err := renderer.Render(ctx, host, config)
	if err != nil {
		return surveyQuestion{}, false
	}
	return surveyQuestion{survey: s, prov: prov, host: host, config: config, render: render}, true
}

func (q surveyQuestion) mark() provisioner.MutationMark {
	return provisioner.CurrentMutationMark(q.host.Name, q.prov.GetName())
}

func (q surveyQuestion) holds(answer surveyedAnswer, maxAge time.Duration) bool {
	return q.survey.holds(answer, q.host.Name, q.prov.GetName(), maxAge)
}

// heldInspection returns the survey's answer to the role check for tags when
// it still holds, without counting it as read by a step.
func (q surveyQuestion) heldInspection(tags []string) (provisioner.ChangeInspection, bool) {
	key, err := q.render.Key(tags)
	if err != nil {
		return provisioner.ChangeInspection{}, false
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	entry, found := q.survey.inspections[key]
	if !found || !q.holds(entry.surveyedAnswer, surveyAnswerMaxAge) {
		return provisioner.ChangeInspection{}, false
	}
	return entry.inspection, true
}

// heldState returns the survey's answer to the role's service-state probe
// when it holds and is younger than maxAge.
func (q surveyQuestion) heldState(maxAge time.Duration) (*detect.ServiceState, bool) {
	key, err := q.render.Key([]string{surveyDetectTag})
	if err != nil {
		return nil, false
	}
	return q.survey.stateByKey(key, q.host.Name, q.prov.GetName(), maxAge)
}

// heldValidation reports whether the survey holds a pass of the role's
// validation younger than maxAge.
func (q surveyQuestion) heldValidation(maxAge time.Duration) bool {
	key, err := q.render.Key([]string{surveyValidateTag})
	if err != nil {
		return false
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	entry, found := q.survey.validations[key]
	return found && q.holds(entry, maxAge)
}

// heldDiff returns what the survey's check-and-diff preview of this render
// printed, when that still holds.
func (q surveyQuestion) heldDiff() (string, bool) {
	key, err := q.render.Key([]string{surveyDiffTag})
	if err != nil {
		return "", false
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	entry, found := q.survey.diffs[key]
	if !found || !q.holds(entry.surveyedAnswer, surveyAnswerMaxAge) {
		return "", false
	}
	return entry.printed, true
}

// askInspection runs the role check for tags and keeps its answer. The mark
// is read before the check starts, so a change that overlaps the check voids
// it.
func (q surveyQuestion) askInspection(ctx context.Context, tags []string) (provisioner.ChangeInspection, error) {
	key, err := q.render.Key(tags)
	if err != nil {
		return provisioner.ChangeInspection{Changed: true}, err
	}
	mark := q.mark()
	var inspection provisioner.ChangeInspection
	if err := runProvisionWatchedPhase(ctx, provisionApplyStallWindow, "provision precheck", func(phaseCtx context.Context) error {
		var checkErr error
		inspection, checkErr = q.render.InspectChanges(phaseCtx, tags)
		return checkErr
	}); err != nil {
		return provisioner.ChangeInspection{Changed: true}, err
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	q.survey.inspections[key] = surveyedInspection{surveyedAnswer: surveyedAnswer{mark: mark, at: q.survey.now()}, inspection: inspection}
	return inspection, nil
}

// askState probes the role's service state and keeps the answer.
func (q surveyQuestion) askState(ctx context.Context) (*detect.ServiceState, error) {
	key, err := q.render.Key([]string{surveyDetectTag})
	if err != nil {
		return nil, err
	}
	mark := q.mark()
	state, err := probeProvisionTaskState(ctx, q.prov, q.host, q.config)
	if err != nil {
		return nil, err
	}
	if state != nil {
		q.survey.keepState(key, state, mark)
	}
	return state, nil
}

// askValidation runs the role's validation and keeps a pass. A validation
// that fails keeps nothing: the step runs it again and reports its failure.
func (q surveyQuestion) askValidation(ctx context.Context) error {
	key, err := q.render.Key([]string{surveyValidateTag})
	if err != nil {
		return err
	}
	mark := q.mark()
	if err := runProvisionPhase(ctx, provisionValidateTimeout, "validate", q.render.Validate); err != nil {
		return err
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	q.survey.validations[key] = surveyedAnswer{mark: mark, at: q.survey.now()}
	return nil
}

// askDiff runs the role's check-and-diff preview, which a dry run prints for
// a replica it would change, and keeps what it printed. A preview that failed
// keeps nothing: the dry run then runs it and reports its error.
func (q surveyQuestion) askDiff(ctx context.Context) {
	key, err := q.render.Key([]string{surveyDiffTag})
	if err != nil {
		return
	}
	mark := q.mark()
	var printed bytes.Buffer
	if err := runProvisionWatchedPhase(ctx, provisionApplyStallWindow, "check and diff", func(phaseCtx context.Context) error {
		// The playbook's stdout and stderr are copied from two goroutines.
		return q.render.CheckDiff(ansiblerun.WithOutputWriter(phaseCtx, &lockedWriter{w: &printed}))
	}); err != nil {
		return
	}
	q.survey.mu.Lock()
	defer q.survey.mu.Unlock()
	q.survey.diffs[key] = surveyedDiff{surveyedAnswer: surveyedAnswer{mark: mark, at: q.survey.now()}, printed: printed.String()}
}

// inspection returns the survey's answer to a role check when it still holds,
// and counts whether the step read it or has to ask.
func (s *convergeSurvey) inspection(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, bool) {
	var (
		inspection provisioner.ChangeInspection
		held       bool
	)
	if q, ok := s.question(ctx, prov, host, config); ok {
		inspection, held = q.heldInspection(tags)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if held {
		s.reused++
	} else {
		s.asked++
	}
	return inspection, held
}

// state returns the survey's answer to a role's service-state probe when it
// still holds for a step.
func (s *convergeSurvey) state(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (*detect.ServiceState, bool) {
	q, ok := s.question(ctx, prov, host, config)
	if !ok {
		return nil, false
	}
	return q.heldState(surveyLivenessMaxAge)
}

// validated reports whether the survey holds a pass of the role's validation
// for this render that a step may rely on.
func (s *convergeSurvey) validated(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) bool {
	q, ok := s.question(ctx, prov, host, config)
	return ok && q.heldValidation(surveyLivenessMaxAge)
}

// diff returns what the survey's check-and-diff preview of this render
// printed, when that still holds.
func (s *convergeSurvey) diff(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (string, bool) {
	q, ok := s.question(ctx, prov, host, config)
	if !ok {
		return "", false
	}
	return q.heldDiff()
}

func (s *convergeSurvey) stateByKey(key, hostName, provisionerName string, maxAge time.Duration) (*detect.ServiceState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.states[key]
	if !found || !s.holds(entry.surveyedAnswer, hostName, provisionerName, maxAge) {
		return nil, false
	}
	copied := *entry.state
	return &copied, true
}

func (s *convergeSurvey) keepState(key string, state *detect.ServiceState, mark provisioner.MutationMark) {
	copied := *state
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[key] = surveyedState{surveyedAnswer: surveyedAnswer{mark: mark, at: s.now()}, state: &copied}
}

// askServiceState reads the installed state of a platform service replica by
// its deploy name and keeps the answer.
func (s *convergeSurvey) askServiceState(ctx context.Context, pool *ssh.Pool, host inventory.Host, deployName string) (*detect.ServiceState, error) {
	mark := provisioner.CurrentMutationMark(host.Name, deployName)
	var state *detect.ServiceState
	if err := runProvisionPhase(ctx, surveyReplicaStateTimeout, "detect", func(phaseCtx context.Context) error {
		var detectErr error
		state, detectErr = newServiceDetectorFn(pool, host).Detect(phaseCtx, deployName)
		return detectErr
	}); err != nil {
		return nil, err
	}
	if state != nil {
		s.keepState(surveyServiceStateKey(host.Name, deployName), state, mark)
	}
	return state, nil
}

// surveyStep is one step's questions: ask puts to the cluster those the
// survey does not hold an answer to, keeps the answers, and reports what it
// learned. answered reports whether the survey holds every answer the step
// will read; a step without it always counts as unanswered.
type surveyStep struct {
	Label    string
	Host     string
	ask      func(ctx context.Context, survey *convergeSurvey) surveyFinding
	answered func(ctx context.Context, survey *convergeSurvey) bool
}

// unanswered returns the steps whose answers the survey does not hold: they
// were never asked, aged out, or a change voided them.
func (s *convergeSurvey) unanswered(ctx context.Context, steps []surveyStep) []surveyStep {
	var stale []surveyStep
	for _, step := range steps {
		if step.answered == nil || !step.answered(ctx, s) {
			stale = append(stale, step)
		}
	}
	return stale
}

type surveyVerdict string

const (
	surveyConverged surveyVerdict = "converged"
	surveyDiffers   surveyVerdict = "differs"
	surveyInstall   surveyVerdict = "not installed"
	surveyRestore   surveyVerdict = "installed but not running"
	surveyUpgrade   surveyVerdict = "not on the release's artifact"
	surveyUnknown   surveyVerdict = "not established"
)

// surveyFinding is what the survey learned about one step. Err is set when a
// question failed; the step then asks for itself.
type surveyFinding struct {
	Label   string
	Host    string
	Verdict surveyVerdict
	Detail  string
	Tasks   []string
	Err     error
}

// roleSurveyQuestions selects what a role survey step asks beyond the role
// check.
type roleSurveyQuestions struct {
	// State asks for the service state first: a service that is absent, or
	// installed and stopped, is provisioned without a role check, as
	// provisionTask does.
	State bool
	// Validate asks for the role's validation of a service the check found
	// converged, as provisionTask does.
	Validate bool
	// Init asks whether the role's init tag would change the host.
	Init bool
}

// roleSurveyStep asks what a step asks of one role on one host, in the step's
// order: the service state, the role check, the role's validation, the init
// check. It asks only what the survey does not already hold.
func roleSurveyStep(label string, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, ask roleSurveyQuestions) surveyStep {
	answered := func(ctx context.Context, s *convergeSurvey) bool {
		q, ok := s.question(ctx, prov, host, config)
		if !ok {
			return false
		}
		if ask.State {
			state, held := q.heldState(surveyLivenessRefreshAge)
			if !held {
				return false
			}
			// A service to install or restore is provisioned without a role check.
			if !serviceExists(state) || provisionNeededWithoutPrecheck(state, config.DeferStart) {
				return true
			}
		}
		inspection, held := q.heldInspection(nil)
		if !held {
			return false
		}
		// A step that changes its host validates and checks initialization afterwards.
		if inspection.Changed {
			return true
		}
		if ask.Validate && !q.heldValidation(surveyLivenessRefreshAge) {
			return false
		}
		if ask.Init {
			_, held = q.heldInspection([]string{"init"})
			return held
		}
		return true
	}
	return surveyStep{Label: label, Host: host.Name, answered: answered, ask: func(ctx context.Context, s *convergeSurvey) surveyFinding {
		finding := surveyFinding{Verdict: surveyUnknown}
		q, ok := s.question(ctx, prov, host, config)
		if !ok {
			finding.Err = fmt.Errorf("%s could not be rendered for the survey", prov.GetName())
			return finding
		}
		if ask.State {
			state, held := q.heldState(surveyLivenessRefreshAge)
			var err error
			if !held {
				state, err = q.askState(ctx)
			}
			// A failed probe is no answer; the role check below still is.
			if err == nil {
				switch {
				case !serviceExists(state):
					finding.Verdict = surveyInstall
					return finding
				case provisionNeededWithoutPrecheck(state, config.DeferStart):
					finding.Verdict = surveyRestore
					return finding
				}
			}
		}
		inspection, held := q.heldInspection(nil)
		if !held {
			var err error
			if inspection, err = q.askInspection(ctx, nil); err != nil {
				finding.Err = err
				return finding
			}
		}
		if inspection.Changed {
			finding.Verdict, finding.Tasks = surveyDiffers, inspection.Tasks
			return finding
		}
		finding.Verdict = surveyConverged
		if ask.Validate && !q.heldValidation(surveyLivenessRefreshAge) {
			if err := q.askValidation(ctx); err != nil {
				finding.Verdict, finding.Err = surveyUnknown, fmt.Errorf("validation: %w", err)
				return finding
			}
		}
		if ask.Init {
			initInspection, initHeld := q.heldInspection([]string{"init"})
			if !initHeld {
				var err error
				if initInspection, err = q.askInspection(ctx, []string{"init"}); err != nil {
					finding.Verdict, finding.Err = surveyUnknown, fmt.Errorf("init check: %w", err)
					return finding
				}
			}
			if initInspection.Changed {
				finding.Verdict, finding.Detail, finding.Tasks = surveyDiffers, "initialization", initInspection.Tasks
			}
		}
		return finding
	}}
}

// run asks every step's questions, at most surveyConcurrency at a time and
// surveyPerHost per host, and returns one finding per step in step order. A
// step whose turn comes after ctx ended is not asked; its finding carries
// ctx's error.
func (s *convergeSurvey) run(ctx context.Context, out io.Writer, steps []surveyStep) []surveyFinding {
	findings := make([]surveyFinding, len(steps))
	if len(steps) == 0 {
		return findings
	}
	global := make(chan struct{}, surveyConcurrency)
	perHost := map[string]chan struct{}{}
	for _, step := range steps {
		if perHost[step.Host] == nil {
			perHost[step.Host] = make(chan struct{}, surveyPerHost)
		}
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
	)
	started := time.Now()
	stopProgress := make(chan struct{})
	var progress sync.WaitGroup
	progress.Go(func() {
		ticker := time.NewTicker(surveyProgressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopProgress:
				return
			case <-ticker.C:
				mu.Lock()
				fmt.Fprintf(out, "  surveyed %d/%d step(s) after %s\n", done, len(steps), time.Since(started).Round(time.Second))
				mu.Unlock()
			}
		}
	})
	acquire := func(slots chan struct{}) bool {
		// A free slot and an ended context are both ready; the context wins.
		if ctx.Err() != nil {
			return false
		}
		select {
		case slots <- struct{}{}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for i, step := range steps {
		wg.Go(func() {
			finding := surveyFinding{Verdict: surveyUnknown, Err: ctx.Err()}
			// The host slot is taken first so a busy host never holds a global
			// slot another host could use.
			if hostSlots := perHost[step.Host]; acquire(hostSlots) {
				if acquire(global) {
					finding = step.ask(ctx, s)
					<-global
				}
				<-hostSlots
			}
			finding.Label, finding.Host = step.Label, step.Host
			findings[i] = finding
			mu.Lock()
			done++
			mu.Unlock()
		})
	}
	wg.Wait()
	close(stopProgress)
	progress.Wait()
	return findings
}

// writeSurveyFindings prints the count of converged steps and one entry for
// every other step: what differs, or why the survey could not tell.
func writeSurveyFindings(out io.Writer, findings []surveyFinding, elapsed time.Duration) {
	hosts := map[string]bool{}
	converged := 0
	for _, finding := range findings {
		hosts[finding.Host] = true
		if finding.Verdict == surveyConverged {
			converged++
		}
	}
	fmt.Fprintf(out, "  %d step(s) on %d host(s) surveyed in %s: %d converged, %d to change or check again\n",
		len(findings), len(hosts), elapsed.Round(time.Second), converged, len(findings)-converged)
	for _, finding := range findings {
		switch finding.Verdict {
		case surveyConverged:
			continue
		case surveyUnknown:
			reason := "no answer"
			if finding.Err != nil {
				reason = firstLine(strings.TrimSpace(finding.Err.Error()))
			}
			fmt.Fprintf(out, "    %s: %s; its step checks it again (%s)\n", finding.Label, finding.Verdict, reason)
		default:
			verdict := string(finding.Verdict)
			if finding.Detail != "" {
				verdict += " (" + finding.Detail + ")"
			}
			fmt.Fprintf(out, "    %s: %s\n", finding.Label, verdict)
			writeProvisionChangeTasks(out, "      ", finding.Tasks)
		}
	}
}

// surveyGateOnce runs a read-only gate, which writes its findings to the writer
// it is given, unless the cluster survey in ctx saw the gate named key pass
// within surveyAnswerMaxAge; then it writes what that pass wrote. Only a pass
// is kept: a gate that refused or could not be read runs again the next time.
// It is for gates whose requirements this command only makes more true (an
// applied migration stays applied); the age bound covers what someone else
// may do to a ledger meanwhile.
func surveyGateOnce(ctx context.Context, out io.Writer, key string, gate func(out io.Writer) error) error {
	survey := convergeSurveyFrom(ctx)
	if survey == nil {
		return gate(out)
	}
	survey.mu.Lock()
	pass, passed := survey.passedGates[key]
	passed = passed && survey.now().Sub(pass.at) < surveyAnswerMaxAge
	survey.mu.Unlock()
	if passed {
		_, err := io.WriteString(out, pass.written)
		return err
	}
	var findings bytes.Buffer
	err := gate(&findings)
	if _, writeErr := out.Write(findings.Bytes()); err == nil {
		err = writeErr
	}
	if err != nil {
		return err
	}
	survey.mu.Lock()
	defer survey.mu.Unlock()
	if survey.passedGates == nil {
		survey.passedGates = map[string]surveyedGate{}
	}
	survey.passedGates[key] = surveyedGate{written: findings.String(), at: survey.now()}
	return nil
}

// stats reports how many role checks the steps read from the survey and how
// many they asked themselves.
func (s *convergeSurvey) stats() (reused, asked int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reused, s.asked
}
