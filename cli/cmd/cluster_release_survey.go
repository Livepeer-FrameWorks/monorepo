package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// The release survey asks, before the first step of `release apply` runs, the
// questions the host convergence stage and the release-pinned dependencies
// ask host by host (converge_survey.go). Each question is rendered the way
// its step renders it, so the step finds the answer under its own key; a step
// rendered differently here simply finds no answer and asks for itself.

// surveySteps lists the questions of the host convergence steps and the
// release-pinned dependency tasks. A step that cannot be rendered is left
// out: its own run reports the error where the operator expects it.
func (c *releaseHostConvergence) surveySteps(steps []releaseHostConvergenceStep, pinned []*orchestrator.Task, dryRun bool) []surveyStep {
	var questions []surveyStep
	for _, step := range steps {
		switch step.Kind {
		case releaseHostStepNodeBaseline:
			questions = append(questions, c.nodeBaselineSurveySteps(step.Label)...)
		case releaseHostStepKafkaTopics:
			// Topic initialization has no precheck; its step runs the role.
		default:
			if step.Task != nil {
				questions = append(questions, c.taskSurveySteps(step.Task, dryRun)...)
			}
		}
	}
	for _, task := range pinned {
		questions = append(questions, c.taskSurveySteps(task, dryRun)...)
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
		questions = append(questions, roleSurveyStep(role.name+" on "+hostName, role.prov, host, role.config, false, false))
	}
	return questions
}

// taskSurveySteps renders task as convergeTaskBefore does: through
// provisionTask's render for a real run, and through the dry-run branch's
// render otherwise. A Yugabyte node of a real run is asked what its two passes
// ask: the role rendered for the master restart scope, with the service
// state, and the role rendered for the tserver restart scope.
func (c *releaseHostConvergence) taskSurveySteps(task *orchestrator.Task, dryRun bool) []surveyStep {
	host, ok := c.manifest.GetHost(task.Host)
	if !ok {
		return nil
	}
	label := fmt.Sprintf("%s on %s", task.Name, task.Host)
	if task.Type == "yugabyte" && !dryRun {
		var questions []surveyStep
		master := withReleaseRuntimeOverrides(task, map[string]any{"restart_scope": "master"})
		if step, ok := c.provisionTaskSurveyStep(label+" (master)", master, false); ok {
			questions = append(questions, step)
		}
		if ops, live := c.yugabyteOps().(sshYugabyteReleaseOps); live {
			if prov, config, _, err := ops.render(task, map[string]any{"restart_scope": "tserver"}); err == nil {
				questions = append(questions, roleSurveyStep(label+" (tserver)", prov, host, config, false, false))
			}
		}
		return questions
	}
	if step, ok := c.provisionTaskSurveyStep(label, task, dryRun); ok {
		return []surveyStep{step}
	}
	return nil
}

func (c *releaseHostConvergence) provisionTaskSurveyStep(label string, task *orchestrator.Task, dryRun bool) (surveyStep, bool) {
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
	if err != nil {
		return surveyStep{}, false
	}
	// A task missing required operator input is refused by its step.
	if len(missingRequiredExternalEnv(task.Type, config.EnvVars)) > 0 {
		return surveyStep{}, false
	}
	initCheck := !dryRun && task.Phase == orchestrator.PhaseInfrastructure &&
		!deferInfrastructureInitialize(task.Type) && infrastructureInitializePrecheckReliable(task.Type)
	return roleSurveyStep(label, prov, host, config, true, initCheck), true
}

// releaseUpgradeSurveySteps lists the questions upgradeServiceOnHost asks of
// every replica of the release's services: its installed state, and, for a
// replica already on the release's artifact, whether its role would change it.
// Each replica is rendered as runUpgrade renders it for a release.
func releaseUpgradeSurveySteps(rc *resolvedCluster, sshPool *ssh.Pool, release *gitops.Manifest, services []string, runtimeData map[string]any) []surveyStep {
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
			questions = append(questions, surveyStep{Label: label, Host: host.Name, ask: func(ctx context.Context, s *convergeSurvey) surveyFinding {
				finding := surveyFinding{Verdict: surveyUnknown}
				state, err := s.askServiceState(ctx, sshPool, host, deployName)
				if err != nil {
					finding.Err = err
					return finding
				}
				firstInstall, err := classifyUpgradeFirstInstall(state, true, serviceName, host.ExternalIP)
				if err != nil {
					finding.Err = err
					return finding
				}
				if firstInstall {
					finding.Verdict = surveyInstall
					return finding
				}
				if !deployedArtifactMatches(state, svcInfo) {
					finding.Verdict, finding.Detail = surveyUpgrade, fmt.Sprintf("%s -> %s", state.Version, upgradeTargetLabel(svcInfo))
					return finding
				}
				config, prov, err := renderUpgradeReplica(rc, sshPool, manifest, host, serviceName, deployName, svcInfo, maps.Clone(runtimeData), state, false)
				if err != nil {
					finding.Err = err
					return finding
				}
				inspection, err := s.askInspection(ctx, prov, host, config, nil)
				if err != nil {
					finding.Err = err
					return finding
				}
				if inspection.Changed {
					finding.Verdict, finding.Detail, finding.Tasks = surveyDiffers, "configuration", inspection.Tasks
					return finding
				}
				finding.Verdict = surveyConverged
				return finding
			}})
		}
	}
	return questions
}

// surveyReleaseUpgrades asks the replica questions of the release's service
// upgrades at once, right before the first upgrade, so the answers are fresh
// when each upgrade reads them. A release whose manifest or runtime data
// cannot be read here asks nothing; each upgrade reports that error itself.
func surveyReleaseUpgrades(cmd *cobra.Command, rc *resolvedCluster, services []string, version string) {
	ctx := cmd.Context()
	if convergeSurveyFrom(ctx) == nil || len(services) == 0 {
		return
	}
	channel, resolved := gitops.ResolveVersion(defaultUpgradeVersion(rc.Manifest, version))
	release, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, resolved)
	if err != nil {
		return
	}
	sshKey := stringFlag(cmd, "ssh-key").Value
	runtimeData, err := rc.RuntimeData(ctx, sshKey)
	if err != nil {
		return
	}
	pool := ssh.NewPool(30*time.Second, sshKey)
	defer pool.Close()
	out := cmd.OutOrStdout()
	surveyCluster(ctx, out, "Replica survey", releaseUpgradeSurveySteps(rc, pool, release, services, runtimeData))
	// Each upgrade's pre-deploy gate reads its service's migration ledgers;
	// reading them for every service now leaves each gate its answer.
	started := time.Now()
	prefetchUpgradeSchemaGates(ctx, rc, pool, rc.Manifest, release.PlatformVersion, services)
	fmt.Fprintf(out, "  migration gates of %d service(s) read in %s\n", len(services), time.Since(started).Round(time.Second))
}

// surveyCluster runs a survey of questions and prints what it found. The
// answers stay in the survey carried by ctx for the steps to read.
func surveyCluster(ctx context.Context, out io.Writer, heading string, questions []surveyStep) {
	survey := convergeSurveyFrom(ctx)
	if survey == nil || len(questions) == 0 {
		return
	}
	ux.Subheading(out, fmt.Sprintf("%s (%d step(s), read-only)", heading, len(questions)))
	started := time.Now()
	findings := survey.run(ctx, out, questions)
	writeSurveyFindings(out, findings, time.Since(started))
}
