package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// The release surveys ask the questions of `release apply`'s steps for many
// steps at once (converge_survey.go):
//
//   - the host survey, before the confirmation prompt, asks every host step
//     and release-pinned dependency for its service state and role check, so
//     the operator sees what the release will change before agreeing to it;
//   - each stage, when it starts, asks its own steps again for what the
//     survey does not hold by then: the service state and the role's
//     validation, which stand for minutes only, and any role check a change
//     voided (refreshSurvey);
//   - the replica survey, before the first service upgrade, asks every
//     replica for its installed state and role check.
//
// Each question is rendered the way its step renders it, so the step finds
// the answer under its own key; a step rendered differently here simply
// finds no answer and asks for itself.

// surveySteps lists the questions of the host convergence steps and the
// release-pinned dependency tasks. With validate, a step that provisionTask
// runs is also asked for its role's validation. A step that cannot be
// rendered is left out: its own run reports the error where the operator
// expects it.
func (c *releaseHostConvergence) surveySteps(steps []releaseHostConvergenceStep, pinned []*orchestrator.Task, dryRun, validate bool) []surveyStep {
	var questions []surveyStep
	for _, step := range steps {
		switch step.Kind {
		case releaseHostStepNodeBaseline:
			questions = append(questions, c.nodeBaselineSurveySteps(step.Label)...)
		case releaseHostStepKafkaTopics:
			// Topic initialization has no precheck; its step runs the role.
		default:
			if step.Task != nil {
				questions = append(questions, c.taskSurveySteps(step.Task, dryRun, validate)...)
			}
		}
	}
	for _, task := range pinned {
		questions = append(questions, c.taskSurveySteps(task, dryRun, validate)...)
	}
	return questions
}

func (c *releaseHostConvergence) nodeBaselineSurveySteps(hostName string) []surveyStep {
	// A replaced node convergence (tests) asks nothing the survey could answer.
	if c.nodeHostFn != nil {
		return nil
	}
	host, ok := c.manifest.GetHost(hostName)
	if !ok {
		return nil
	}
	roles, err := nodeHostRoles(c.pool, c.manifest, host, false)
	if err != nil {
		return nil
	}
	questions := make([]surveyStep, 0, len(roles))
	for _, role := range roles {
		if surveyable(role.prov) {
			// The node roles manage no service: their step asks the role check alone.
			questions = append(questions, roleSurveyStep(role.name+" on "+hostName, role.prov, host, role.config, roleSurveyQuestions{}))
		}
	}
	return questions
}

// refreshSurvey asks, at once, the questions of the stage that is about to
// walk steps and tasks whose answers the survey does not hold: the service
// states and validations, which stand for that stage only, and the role
// checks that aged out or that a change voided. While every answer holds it
// asks nothing. It returns ctx's error when the command was cancelled, so no
// stage starts on a survey that was cut short.
func (c *releaseHostConvergence) refreshSurvey(ctx context.Context, steps []releaseHostConvergenceStep, tasks []*orchestrator.Task, dryRun bool) error {
	survey := convergeSurveyFrom(ctx)
	if survey == nil {
		return ctx.Err()
	}
	// A dry run validates nothing, as its steps do not.
	stale := survey.unanswered(ctx, c.surveySteps(steps, tasks, dryRun, !dryRun))
	if len(stale) == 0 {
		return ctx.Err()
	}
	out := c.cmd.OutOrStdout()
	fmt.Fprintf(out, "\nAsking %d step(s) at once what the survey does not hold: service state, role validation, and role checks a change voided\n", len(stale))
	started := time.Now()
	writeSurveyFindings(out, survey.run(ctx, out, stale), time.Since(started))
	return ctx.Err()
}

// taskSurveySteps renders task as convergeTaskBefore does: through
// provisionTask's render for a real run, and through the dry-run branch's
// render otherwise. A Yugabyte node of a real run is asked what its two passes
// ask: the role rendered for the master restart scope, with the service
// state, and the role rendered for the tserver restart scope.
func (c *releaseHostConvergence) taskSurveySteps(task *orchestrator.Task, dryRun, validate bool) []surveyStep {
	host, ok := c.manifest.GetHost(task.Host)
	if !ok {
		return nil
	}
	label := fmt.Sprintf("%s on %s", task.Name, task.Host)
	if task.Type == "yugabyte" && !dryRun {
		var questions []surveyStep
		master := withReleaseRuntimeOverrides(task, map[string]any{"restart_scope": "master"})
		if step, ok := c.provisionTaskSurveyStep(label+" (master)", master, false, validate); ok {
			questions = append(questions, step)
		}
		if ops, live := c.yugabyteOps().(sshYugabyteReleaseOps); live {
			if prov, config, _, err := ops.render(task, map[string]any{"restart_scope": "tserver"}); err == nil && surveyable(prov) {
				// The tserver pass reads the role check alone (TserverConfigDrift).
				questions = append(questions, roleSurveyStep(label+" (tserver)", prov, host, config, roleSurveyQuestions{}))
			}
		}
		return questions
	}
	if step, ok := c.provisionTaskSurveyStep(label, task, dryRun, validate); ok {
		return []surveyStep{step}
	}
	return nil
}

func (c *releaseHostConvergence) provisionTaskSurveyStep(label string, task *orchestrator.Task, dryRun, validate bool) (surveyStep, bool) {
	host, ok := c.manifest.GetHost(task.Host)
	if !ok {
		return surveyStep{}, false
	}
	manifest := c.manifest
	if !dryRun {
		view, err := provisionTaskManifest(task, c.manifest)
		if err != nil {
			return surveyStep{}, false
		}
		manifest = view
	}
	prov, config, err := renderProvisionTask(task, c.pool, manifest, false, c.taskRuntimeData(task), c.manifestDir, c.sharedEnv, c.clusterEnvs, c.releaseRepos)
	if err != nil || !surveyable(prov) {
		return surveyStep{}, false
	}
	// A task missing required operator input is refused by its step.
	if len(missingRequiredExternalEnv(task.Type, config.EnvVars)) > 0 {
		return surveyStep{}, false
	}
	return roleSurveyStep(label, prov, host, config, roleSurveyQuestions{
		State: true,
		// provisionTask validates a started service; a dry run validates nothing.
		Validate: validate && !dryRun && !config.DeferStart,
		Init: !dryRun && task.Phase == orchestrator.PhaseInfrastructure &&
			!deferInfrastructureInitialize(task.Type) && infrastructureInitializePrecheckReliable(task.Type),
	}), true
}

// releaseUpgradeSurveySteps lists the questions upgradeServiceOnHost asks of
// every replica of the release's services: its installed state, and, for a
// replica already on the release's artifact, whether its role would change it.
// With dryRun it also asks for the check-and-diff preview a dry run prints for
// a replica it would change. Each replica is rendered as runUpgrade renders it
// for a release.
func releaseUpgradeSurveySteps(rc *resolvedCluster, sshPool *ssh.Pool, release *gitops.Manifest, services []string, runtimeData map[string]any, dryRun bool) []surveyStep {
	manifest := rc.Manifest
	var questions []surveyStep
	for _, serviceName := range services {
		deployName := releaseDeployName(manifest, serviceName)
		hosts, found := resolveUpgradeHosts(manifest, serviceName)
		if !found {
			continue
		}
		svcInfo, err := upgradeReleaseInfo(release, deployName)
		if err != nil {
			continue
		}
		for _, host := range hosts {
			label := fmt.Sprintf("%s on %s", serviceName, host.Name)
			stateKey := surveyServiceStateKey(host.Name, deployName)
			render := func(state *detect.ServiceState) (provisioner.ServiceConfig, provisioner.Provisioner, error) {
				return renderUpgradeReplica(rc, sshPool, manifest, host, serviceName, deployName, svcInfo, maps.Clone(runtimeData), state, !state.Exists)
			}
			// previewed reports whether the survey holds what a dry run prints for a replica it would change.
			previewed := func(q surveyQuestion) bool {
				if _, canPreview := q.prov.(provisioner.CheckDiffer); !dryRun || !canPreview {
					return true
				}
				_, held := q.heldDiff()
				return held
			}
			answered := func(ctx context.Context, s *convergeSurvey) bool {
				state, ok := s.stateByKey(stateKey, host.Name, deployName, surveyLivenessRefreshAge)
				if !ok {
					return false
				}
				config, prov, renderErr := render(state)
				if renderErr != nil {
					// Nothing to ask: the upgrade reports the render error.
					return true
				}
				q, ok := s.question(ctx, prov, host, config)
				if !ok {
					return false
				}
				// A replica to install or move to the release's artifact is deployed without a role check.
				if !state.Exists || !deployedArtifactMatches(state, svcInfo) {
					return previewed(q)
				}
				inspection, held := q.heldInspection(nil)
				return held && (!inspection.Changed || previewed(q))
			}
			questions = append(questions, surveyStep{Label: label, Host: host.Name, answered: answered, ask: func(ctx context.Context, s *convergeSurvey) surveyFinding {
				finding := surveyFinding{Verdict: surveyUnknown}
				state, held := s.stateByKey(stateKey, host.Name, deployName, surveyLivenessRefreshAge)
				if !held {
					var err error
					if state, err = s.askServiceState(ctx, sshPool, host, deployName); err != nil {
						finding.Err = err
						return finding
					}
				}
				firstInstall, err := classifyUpgradeFirstInstall(state, true, serviceName, host.ExternalIP)
				if err != nil {
					finding.Err = err
					return finding
				}
				config, prov, err := render(state)
				if err != nil {
					finding.Err = err
					return finding
				}
				q, ok := s.question(ctx, prov, host, config)
				if !ok {
					finding.Err = fmt.Errorf("%s could not be rendered for the survey", prov.GetName())
					return finding
				}
				switch {
				case firstInstall:
					finding.Verdict = surveyInstall
				case !deployedArtifactMatches(state, svcInfo):
					finding.Verdict, finding.Detail = surveyUpgrade, fmt.Sprintf("%s -> %s", state.Version, upgradeTargetLabel(svcInfo))
					if state.Version == svcInfo.Version {
						// deployedArtifactMatches refused on the image digest alone.
						finding.Detail = fmt.Sprintf("%s was rebuilt: same version, another image digest", state.Version)
					}
				default:
					inspection, inspected := q.heldInspection(nil)
					if !inspected {
						if inspection, err = q.askInspection(ctx, nil); err != nil {
							finding.Err = err
							return finding
						}
					}
					if !inspection.Changed {
						finding.Verdict = surveyConverged
						return finding
					}
					finding.Verdict, finding.Detail, finding.Tasks = surveyDiffers, "its role would change the host", inspection.Tasks
				}
				// A dry run prints the role's check-and-diff preview of a replica it would change.
				if dryRun && !previewed(q) {
					q.askDiff(ctx)
				}
				return finding
			}})
		}
	}
	return questions
}

// releaseReplicaSurvey asks the replica questions of a release's service
// upgrades. A nil survey asks nothing.
type releaseReplicaSurvey struct {
	cmd         *cobra.Command
	rc          *resolvedCluster
	pool        *ssh.Pool
	release     *gitops.Manifest
	runtimeData map[string]any
	dryRun      bool
}

// newReleaseReplicaSurvey prepares the replica survey of the release at
// version. It returns nil when the command carries no cluster survey, or when
// the release manifest or runtime data cannot be read here; each upgrade
// reports that error itself.
func newReleaseReplicaSurvey(cmd *cobra.Command, rc *resolvedCluster, version string, dryRun bool) *releaseReplicaSurvey {
	ctx := cmd.Context()
	if convergeSurveyFrom(ctx) == nil {
		return nil
	}
	channel, resolved := gitops.ResolveVersion(defaultUpgradeVersion(rc.Manifest, version))
	release, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, resolved)
	if err != nil {
		return nil
	}
	sshKey := stringFlag(cmd, "ssh-key").Value
	runtimeData, err := rc.RuntimeData(ctx, sshKey)
	if err != nil {
		return nil
	}
	return &releaseReplicaSurvey{cmd: cmd, rc: rc, pool: ssh.NewPool(30*time.Second, sshKey), release: release, runtimeData: runtimeData, dryRun: dryRun}
}

func (r *releaseReplicaSurvey) close() {
	if r != nil {
		_ = r.pool.Close() //nolint:errcheck // nothing to do about a pool that did not close
	}
}

// all asks the questions of every replica of services at once, right before
// the first upgrade, so the answers are fresh when each upgrade reads them,
// and reads the migration gates of the services. It returns the command's
// context error when the command was cancelled meanwhile: an upgrade must not
// start on a survey that was cut short.
func (r *releaseReplicaSurvey) all(services []string) error {
	if r == nil || len(services) == 0 {
		return nil
	}
	ctx, out := r.cmd.Context(), r.cmd.OutOrStdout()
	if err := surveyCluster(ctx, out, "Replica survey", releaseUpgradeSurveySteps(r.rc, r.pool, r.release, services, r.runtimeData, r.dryRun)); err != nil {
		return err
	}
	// Each upgrade's pre-deploy gate reads its service's migration ledgers;
	// reading them for every service now leaves each gate its answer.
	started := time.Now()
	prefetchUpgradeSchemaGates(ctx, r.rc, r.pool, r.rc.Manifest, r.release.PlatformVersion, services)
	fmt.Fprintf(out, "  migration gates of %d service(s) read in %s\n", len(services), time.Since(started).Round(time.Second))
	return ctx.Err()
}

// refresh asks, at once, the questions of service's replicas whose answers
// the survey does not hold by the time its upgrade starts: they aged out, or
// an earlier upgrade changed their host. While every answer holds it asks
// nothing. It returns the command's context error when the command was
// cancelled.
func (r *releaseReplicaSurvey) refresh(service string) error {
	if r == nil {
		return nil
	}
	ctx := r.cmd.Context()
	stale := convergeSurveyFrom(ctx).unanswered(ctx, releaseUpgradeSurveySteps(r.rc, r.pool, r.release, []string{service}, r.runtimeData, r.dryRun))
	if len(stale) > 0 {
		convergeSurveyFrom(ctx).run(ctx, r.cmd.OutOrStdout(), stale)
	}
	return ctx.Err()
}

// surveyCluster runs a survey of questions and prints what it found. The
// answers stay in the survey carried by ctx for the steps to read. It returns
// ctx's error when the command was cancelled while the survey ran: its steps
// would otherwise go on, each asking for itself.
func surveyCluster(ctx context.Context, out io.Writer, heading string, questions []surveyStep) error {
	survey := convergeSurveyFrom(ctx)
	if survey == nil || len(questions) == 0 {
		return ctx.Err()
	}
	ux.Subheading(out, fmt.Sprintf("%s (%d step(s), read-only)", heading, len(questions)))
	started := time.Now()
	findings := survey.run(ctx, out, questions)
	writeSurveyFindings(out, findings, time.Since(started))
	return ctx.Err()
}
