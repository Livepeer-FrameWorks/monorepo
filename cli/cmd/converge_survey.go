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
// questions the step itself asks before it changes anything: is the service
// installed and running, and would its role change the host. The steps walk
// hosts in an order that keeps the cluster serving, so asked one step at a
// time those questions decide how long a command takes on a cluster that
// needs no change. The survey asks them for all steps at once, and each step
// then reads its answer instead of asking again.
//
// An answer is reused only while it still describes the host:
//
//   - the step renders the same playbook, tags and role variables the survey
//     asked about (provisioner.InspectionKeyer),
//   - since the survey asked, no run of that role changed any host and no
//     host-level role changed that host (provisioner.CurrentMutationMark), and
//   - it is younger than surveyAnswerMaxAge.
//
// A step whose answer is missing or no longer holds asks for itself, exactly
// as it does without a survey. A survey therefore never makes a step skip
// work it would otherwise do, and a failed survey question is not an answer.
type convergeSurvey struct {
	mu          sync.Mutex
	inspections map[string]surveyedInspection
	states      map[string]surveyedState
	diffs       map[string]surveyedDiff
	// completedMigrations holds the required data migrations a gate of this
	// command read as completed (datamigrate_states.go).
	completedMigrations map[string]datamigrate.LiveStatus
	// passedGates holds, by gate, what each read-only gate that passed wrote
	// (surveyGateOnce).
	passedGates map[string]string
	reused      int
	asked       int
	// now replaces the clock in tests.
	now func() time.Time
}

type surveyedInspection struct {
	inspection provisioner.ChangeInspection
	mark       provisioner.MutationMark
	at         time.Time
}

type surveyedState struct {
	state *detect.ServiceState
	mark  provisioner.MutationMark
	at    time.Time
}

type surveyedDiff struct {
	printed string
	mark    provisioner.MutationMark
	at      time.Time
}

// surveySubstrateRoles are the host-level roles every service on a host sits
// on: a run of one can change what any other role's check reports there.
var surveySubstrateRoles = []string{"node-baseline", "node-tuning"}

const (
	// surveyAnswerMaxAge bounds how long an answer stands in for asking again.
	// Nothing tells the survey about a change it did not make (a crashed
	// service, another operator), so an answer ages out instead.
	surveyAnswerMaxAge = 15 * time.Minute
	// surveyConcurrency bounds the questions asked at once from the operator's
	// machine; a role check is an ansible-playbook process.
	surveyConcurrency = 16
	// surveyPerHost bounds the questions asked of one host at once, well under
	// sshd's default MaxStartups and MaxSessions.
	surveyPerHost = 4
	// surveyProgressInterval is how often a running survey reports its count.
	surveyProgressInterval = 15 * time.Second
)

// surveyDetectTag keys a role's service-state answer apart from the role
// checks of the same render.
const surveyDetectTag = "\x00detect"

func newConvergeSurvey() *convergeSurvey {
	return &convergeSurvey{
		inspections: map[string]surveyedInspection{},
		states:      map[string]surveyedState{},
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

func surveyMark(hostName, provisionerName string) provisioner.MutationMark {
	return provisioner.CurrentMutationMark(hostName, provisionerName, surveySubstrateRoles)
}

func surveyKey(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (string, bool) {
	keyer, ok := prov.(provisioner.InspectionKeyer)
	if !ok {
		return "", false
	}
	key, err := keyer.InspectionKey(ctx, host, config, tags)
	if err != nil {
		return "", false
	}
	return key, true
}

// surveyServiceStateKey keys the installed state of a platform service
// replica, which is read by deploy name alone.
func surveyServiceStateKey(hostName, deployName string) string {
	return "service-state\x00" + hostName + "\x00" + deployName
}

func (s *convergeSurvey) holds(mark provisioner.MutationMark, at time.Time, hostName, provisionerName string) bool {
	return mark == surveyMark(hostName, provisionerName) && s.now().Sub(at) < surveyAnswerMaxAge
}

// inspection returns the survey's answer to a role check when it still holds.
func (s *convergeSurvey) inspection(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, bool) {
	key, ok := surveyKey(ctx, prov, host, config, tags)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok {
		if entry, found := s.inspections[key]; found && s.holds(entry.mark, entry.at, host.Name, prov.GetName()) {
			s.reused++
			return entry.inspection, true
		}
	}
	s.asked++
	return provisioner.ChangeInspection{}, false
}

// state returns the survey's answer to a role's service-state probe when it
// still holds.
func (s *convergeSurvey) state(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (*detect.ServiceState, bool) {
	key, ok := surveyKey(ctx, prov, host, config, []string{surveyDetectTag})
	if !ok {
		return nil, false
	}
	return s.stateByKey(key, host.Name, prov.GetName())
}

func (s *convergeSurvey) stateByKey(key, hostName, provisionerName string) (*detect.ServiceState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.states[key]
	if !found || !s.holds(entry.mark, entry.at, hostName, provisionerName) {
		return nil, false
	}
	copied := *entry.state
	return &copied, true
}

func (s *convergeSurvey) keepState(key string, state *detect.ServiceState, mark provisioner.MutationMark) {
	copied := *state
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[key] = surveyedState{state: &copied, mark: mark, at: s.now()}
}

// askInspection runs the role check and keeps its answer. The mark is read
// before the check starts, so a role run that overlaps the check voids it.
func (s *convergeSurvey) askInspection(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, error) {
	key, keyed := surveyKey(ctx, prov, host, config, tags)
	mark := surveyMark(host.Name, prov.GetName())
	inspection, err := runProvisionInspectChanges(ctx, prov, host, config, tags)
	if err != nil {
		return inspection, err
	}
	if keyed {
		s.mu.Lock()
		s.inspections[key] = surveyedInspection{inspection: inspection, mark: mark, at: s.now()}
		s.mu.Unlock()
	}
	return inspection, nil
}

// askState probes a role's service state and keeps the answer.
func (s *convergeSurvey) askState(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (*detect.ServiceState, error) {
	key, keyed := surveyKey(ctx, prov, host, config, []string{surveyDetectTag})
	mark := surveyMark(host.Name, prov.GetName())
	state, err := probeProvisionTaskState(ctx, prov, host, config)
	if err != nil {
		return nil, err
	}
	if keyed && state != nil {
		s.keepState(key, state, mark)
	}
	return state, nil
}

// askServiceState reads the installed state of a platform service replica by
// its deploy name and keeps the answer.
func (s *convergeSurvey) askServiceState(ctx context.Context, pool *ssh.Pool, host inventory.Host, deployName string) (*detect.ServiceState, error) {
	mark := surveyMark(host.Name, deployName)
	state, err := newServiceDetectorFn(pool, host).Detect(ctx, deployName)
	if err != nil {
		return nil, err
	}
	if state != nil {
		s.keepState(surveyServiceStateKey(host.Name, deployName), state, mark)
	}
	return state, nil
}

// surveyDiffTag keys the check-and-diff preview of a render apart from its
// role checks.
const surveyDiffTag = "\x00diff"

// askDiff runs the role's check-and-diff preview, which a dry run prints for
// a replica it would change, and keeps what it printed. A role without a
// preview, or a preview that failed, keeps nothing: the dry run then runs it
// and reports its error.
func (s *convergeSurvey) askDiff(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) {
	checker, ok := prov.(provisioner.CheckDiffer)
	if !ok {
		return
	}
	key, keyed := surveyKey(ctx, prov, host, config, []string{surveyDiffTag})
	if !keyed {
		return
	}
	mark := surveyMark(host.Name, prov.GetName())
	var printed bytes.Buffer
	// The playbook's stdout and stderr are copied from two goroutines.
	if err := checker.CheckDiff(ansiblerun.WithOutputWriter(ctx, &lockedWriter{w: &printed}), host, config); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diffs[key] = surveyedDiff{printed: printed.String(), mark: mark, at: s.now()}
}

// diff returns what the survey's check-and-diff preview of this render
// printed, when that still holds.
func (s *convergeSurvey) diff(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (string, bool) {
	key, ok := surveyKey(ctx, prov, host, config, []string{surveyDiffTag})
	if !ok {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.diffs[key]
	if !found || !s.holds(entry.mark, entry.at, host.Name, prov.GetName()) {
		return "", false
	}
	return entry.printed, true
}

// surveyStep is one step's questions: ask puts them to the cluster, keeps the
// answers in the survey, and reports what it learned. answered reports
// whether the survey still holds every answer the step will read; a step
// without it always counts as unanswered.
type surveyStep struct {
	Label    string
	Host     string
	ask      func(ctx context.Context, survey *convergeSurvey) surveyFinding
	answered func(ctx context.Context, survey *convergeSurvey) bool
}

// unanswered returns the steps whose answers the survey no longer holds: they
// aged out, or a role run voided them.
func (s *convergeSurvey) unanswered(ctx context.Context, steps []surveyStep) []surveyStep {
	var stale []surveyStep
	for _, step := range steps {
		if step.answered == nil || !step.answered(ctx, s) {
			stale = append(stale, step)
		}
	}
	return stale
}

// heldInspection returns the survey's answer to the role check when it still
// holds, without counting it as read by a step.
func (s *convergeSurvey) heldInspection(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, bool) {
	key, ok := surveyKey(ctx, prov, host, config, tags)
	if !ok {
		return provisioner.ChangeInspection{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.inspections[key]
	if !found || !s.holds(entry.mark, entry.at, host.Name, prov.GetName()) {
		return provisioner.ChangeInspection{}, false
	}
	return entry.inspection, true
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

// roleSurveyStep asks what provisionTask asks of one role on one host. With
// detectState it asks for the service state first: a service that is absent,
// or installed and stopped, is provisioned without a role check, as its step
// does. With initCheck it also asks whether the role's init tag would change
// the host.
func roleSurveyStep(label string, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, detectState, initCheck bool) surveyStep {
	answered := func(ctx context.Context, s *convergeSurvey) bool {
		if detectState {
			state, ok := s.state(ctx, prov, host, config)
			if !ok {
				return false
			}
			// A service to install or restore is provisioned without a role check.
			if !serviceExists(state) || provisionNeededWithoutPrecheck(state, config.DeferStart) {
				return true
			}
		}
		inspection, ok := s.heldInspection(ctx, prov, host, config, nil)
		if !ok {
			return false
		}
		// A step that changes its host asks about initialization afterwards.
		if inspection.Changed || !initCheck {
			return true
		}
		_, ok = s.heldInspection(ctx, prov, host, config, []string{"init"})
		return ok
	}
	return surveyStep{Label: label, Host: host.Name, answered: answered, ask: func(ctx context.Context, s *convergeSurvey) surveyFinding {
		finding := surveyFinding{Verdict: surveyUnknown}
		if detectState {
			state, err := s.askState(ctx, prov, host, config)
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
		inspection, err := s.askInspection(ctx, prov, host, config, nil)
		if err != nil {
			finding.Err = err
			return finding
		}
		if inspection.Changed {
			finding.Verdict, finding.Tasks = surveyDiffers, inspection.Tasks
			return finding
		}
		finding.Verdict = surveyConverged
		if initCheck {
			initInspection, initErr := s.askInspection(ctx, prov, host, config, []string{"init"})
			if initErr != nil {
				finding.Verdict, finding.Err = surveyUnknown, fmt.Errorf("init check: %w", initErr)
				return finding
			}
			if initInspection.Changed {
				finding.Verdict, finding.Detail, finding.Tasks = surveyDiffers, "initialization", initInspection.Tasks
			}
		}
		return finding
	}}
}

// run asks every step's questions, at most surveyConcurrency at a time and
// surveyPerHost per host, and returns one finding per step in step order.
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
// it is given, unless the cluster survey in ctx already saw the gate named key
// pass; then it writes what that pass wrote. Only a pass is kept: a gate that
// refused or could not be read runs again the next time. It is for gates whose
// requirements only become more true while a command runs.
func surveyGateOnce(ctx context.Context, out io.Writer, key string, gate func(out io.Writer) error) error {
	survey := convergeSurveyFrom(ctx)
	if survey == nil {
		return gate(out)
	}
	survey.mu.Lock()
	written, passed := survey.passedGates[key]
	survey.mu.Unlock()
	if passed {
		_, err := io.WriteString(out, written)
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
		survey.passedGates = map[string]string{}
	}
	survey.passedGates[key] = findings.String()
	return nil
}

// stats reports how many role checks the steps read from the survey and how
// many they asked themselves.
func (s *convergeSurvey) stats() (reused, asked int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reused, s.asked
}
