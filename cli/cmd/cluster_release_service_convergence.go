package cmd

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/orchestrator"
)

// Release service convergence applies the roles of the stateful data services
// and the managed dependencies to every host that runs them, so a role fix
// (log rotation, retention, flags, reload handling) reaches running clusters
// without `cluster provision --force`. Each host runs its role's check-mode
// precheck first and is skipped when converged. A host whose role reports a
// change to a stateful service converges alone: the rest of the service must pass its health gate
// before the role touches the host, the whole service must pass it again
// before the next host starts (convergeGated), and the first
// gate that does not pass stops the stage with every later host untouched. A
// rerun resumes where the cluster still diverges, because converged hosts are
// skipped and each remaining change is gated on a healthy service first.
const releaseHostStepService = "service"

// releaseServiceStage is one service of the stage, run in the order of
// releaseServiceStages.
type releaseServiceStage struct {
	name      string
	taskTypes []string
	// include narrows the stage to some tasks of its types; nil takes all.
	include func(*orchestrator.Task) bool
	// describe prints the stage's line of the release plan.
	describe func(out io.Writer, tasks []*orchestrator.Task)
	run      func(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error
}

func releaseServiceStages() []releaseServiceStage {
	return []releaseServiceStage{
		{name: "yugabyte", taskTypes: []string{"yugabyte"}, describe: describeYugabyteConvergence, run: runYugabyteConvergence},
		// Named PostgreSQL instances (support databases such as Chatwoot's); the
		// primary database's lifecycle runs through the service database step.
		{name: "postgres", taskTypes: []string{"postgres"}, include: isPostgresInstanceTask, describe: describePostgresConvergence, run: runPostgresConvergence},
		{name: "clickhouse", taskTypes: []string{"clickhouse"}, describe: describeClickHouseConvergence, run: runClickHouseConvergence},
		{name: "kafka", taskTypes: []string{"kafka-controller", "kafka"}, describe: describeKafkaConvergence, run: runKafkaConvergence},
		// Callers first: vmagent, vmauth and vmalert start presenting
		// credentials, which a server without auth ignores, before
		// VictoriaMetrics and Alertmanager start requiring them.
		{name: "observability", taskTypes: []string{"vmagent", "vmauth", "vmalert", "alertmanager", "victoriametrics"}, describe: describeObservabilityConvergence, run: runObservabilityConvergence},
		{name: "proxies", taskTypes: []string{"nginx", "caddy"}, describe: describeProxyConvergence, run: runProxyConvergence},
		{name: "compose dependencies", taskTypes: []string{"chatwoot", "listmonk", "metabase", "grafana"}, describe: describeComposeDependencyConvergence, run: runComposeDependencyConvergence},
	}
}

func isPostgresInstanceTask(task *orchestrator.Task) bool {
	return task.InstanceID != ""
}

// planReleaseServiceSteps returns one step per planner task of every service
// stage, grouped by stage in stage order and, within a stage, by cluster, by
// the stage's task type order, then by host. It performs no I/O.
func planReleaseServiceSteps(plan *orchestrator.ExecutionPlan) []releaseHostConvergenceStep {
	if plan == nil {
		return nil
	}
	var steps []releaseHostConvergenceStep
	for _, stage := range releaseServiceStages() {
		rank := map[string]int{}
		for i, taskType := range stage.taskTypes {
			rank[taskType] = i
		}
		var tasks []*orchestrator.Task
		for _, task := range plan.AllTasks {
			if task == nil {
				continue
			}
			if _, ok := rank[task.Type]; ok && (stage.include == nil || stage.include(task)) {
				tasks = append(tasks, task)
			}
		}
		sort.SliceStable(tasks, func(i, j int) bool {
			if tasks[i].ClusterID != tasks[j].ClusterID {
				return tasks[i].ClusterID < tasks[j].ClusterID
			}
			if rank[tasks[i].Type] != rank[tasks[j].Type] {
				return rank[tasks[i].Type] < rank[tasks[j].Type]
			}
			return tasks[i].Host < tasks[j].Host
		})
		for _, task := range tasks {
			steps = append(steps, releaseHostConvergenceStep{Kind: releaseHostStepService, Label: task.Host, Group: stage.name, Task: task})
		}
	}
	return steps
}

// releaseServiceTasks groups the service steps by stage name.
func releaseServiceTasks(steps []releaseHostConvergenceStep) map[string][]*orchestrator.Task {
	byStage := map[string][]*orchestrator.Task{}
	for _, step := range steps {
		if step.Kind == releaseHostStepService && step.Task != nil {
			byStage[step.Group] = append(byStage[step.Group], step.Task)
		}
	}
	return byStage
}

// writeReleaseServiceConvergencePlan prints one line per service stage, and
// under Yugabyte its engine step for the pinned yugabyteEngine.
func writeReleaseServiceConvergencePlan(out io.Writer, steps []releaseHostConvergenceStep, yugabyteEngine string) {
	byStage := releaseServiceTasks(steps)
	for _, stage := range releaseServiceStages() {
		if tasks := byStage[stage.name]; len(tasks) > 0 {
			stage.describe(out, tasks)
			if stage.name == "yugabyte" {
				describeYugabyteEngine(out, yugabyteEngine)
			}
		}
	}
}

// runReleaseServices runs every service stage in order; a failure stops the
// stage with the remaining hosts untouched.
func (c *releaseHostConvergence) runReleaseServices(ctx context.Context, steps []releaseHostConvergenceStep, dryRun bool) error {
	byStage := releaseServiceTasks(steps)
	for _, stage := range releaseServiceStages() {
		tasks := byStage[stage.name]
		if len(tasks) == 0 {
			continue
		}
		if err := c.refreshSurvey(ctx, nil, tasks, dryRun); err != nil {
			return err
		}
		if err := stage.run(ctx, c, tasks, dryRun); err != nil {
			return fmt.Errorf("%s: %w", stage.name, err)
		}
	}
	return nil
}

// releaseRuntimeOverridesKey names the task metadata whose entries
// convergeTaskBefore adds to the runtime data it renders the task with.
const releaseRuntimeOverridesKey = "release_runtime_overrides"

func releaseRuntimeOverrides(task *orchestrator.Task) map[string]any {
	if overrides, ok := task.Metadata[releaseRuntimeOverridesKey].(map[string]any); ok {
		return overrides
	}
	return nil
}

// withReleaseRuntimeOverrides returns a copy of task that renders with
// overrides added to its runtime data.
func withReleaseRuntimeOverrides(task *orchestrator.Task, overrides map[string]any) *orchestrator.Task {
	clone := *task
	clone.Metadata = make(map[string]any, len(task.Metadata)+1)
	for k, v := range task.Metadata {
		clone.Metadata[k] = v
	}
	merged := map[string]any{}
	for k, v := range releaseRuntimeOverrides(task) {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	clone.Metadata[releaseRuntimeOverridesKey] = merged
	return &clone
}

// serviceGateTiming bounds how long a gate waits for a service to be healthy.
type serviceGateTiming struct {
	Timeout  time.Duration
	Interval time.Duration
}

// serviceProblem is one finding of a service gate. Host names the host whose
// own state the finding describes; an empty Host is a finding about the
// service as a whole, which no single host accounts for.
type serviceProblem struct {
	Host   string
	Detail string
}

func joinServiceProblems(problems []serviceProblem) string {
	details := make([]string, 0, len(problems))
	for _, problem := range problems {
		details = append(details, problem.Detail)
	}
	return strings.Join(details, "; ")
}

// pollServiceGate re-evaluates check until it reports no problem other than
// those of host tolerated, timing passes, or ctx ends, and reports the last
// problems on timeout. It returns the tolerated host's problems of the read
// that passed. An empty tolerated tolerates nothing.
func pollServiceGate(ctx context.Context, timing serviceGateTiming, what string, tolerated string, check func() []serviceProblem) ([]serviceProblem, error) {
	deadline := time.Now().Add(timing.Timeout)
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("stopped while %s: %w", what, err)
		}
		var blocking, own []serviceProblem
		for _, problem := range check() {
			if tolerated != "" && problem.Host == tolerated {
				own = append(own, problem)
			} else {
				blocking = append(blocking, problem)
			}
		}
		if len(blocking) == 0 {
			return own, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s: not healthy within %s: %s", what, timing.Timeout, joinServiceProblems(blocking))
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped while %s (%s): %w", what, joinServiceProblems(blocking), ctx.Err())
		case <-time.After(timing.Interval):
		}
	}
}

// convergeGated converges one host through its role. When the precheck finds
// a change, the gate must report no problems on any other host and none about
// the service as a whole before the role changes the host, and no problems at
// all after it, so the next host starts only once the service recovered. The
// changed host's own problems do not hold its change back: a host that is
// already down loses the service nothing more when it changes, and the change
// may be what repairs it, as for the only node of a single-node service. A
// converged host passes neither gate, and a dry run evaluates neither.
func (c *releaseHostConvergence) convergeGated(ctx context.Context, task *orchestrator.Task, dryRun bool, out io.Writer, timing serviceGateTiming, service string, gate func() []serviceProblem) error {
	changed := false
	beforeChange := func() error {
		changed = true
		if dryRun {
			return nil
		}
		own, err := pollServiceGate(ctx, timing, fmt.Sprintf("waiting for %s to be healthy before changing %s", service, task.Host), task.Host, gate)
		if err != nil {
			return err
		}
		if len(own) > 0 {
			ux.Warn(out, fmt.Sprintf("changing %s while it is unhealthy; the rest of %s is healthy, so the change takes nothing more down: %s", task.Host, service, joinServiceProblems(own)))
		}
		return nil
	}
	if err := c.convergeTaskBefore(ctx, task, dryRun, out, beforeChange); err != nil {
		return err
	}
	if !changed || dryRun {
		return nil
	}
	if _, err := pollServiceGate(ctx, timing, fmt.Sprintf("waiting for %s to recover after changing %s", service, task.Host), "", gate); err != nil {
		return err
	}
	fmt.Fprintf(out, "    %s healthy after changing %s\n", service, task.Host)
	return nil
}

// releaseServiceOps replaces the live service probes, restarts, and gate
// timeouts of the service stages in tests.
type releaseServiceOps struct {
	yugabyte   yugabyteReleaseOps
	kafka      kafkaReleaseOps
	clickhouse clickhouseReleaseOps
	// clickhouseAuth surveys and activates ClickHouse cluster credentials.
	clickhouseAuth clickhouseAuthRunner
	timing         *serviceGateTiming
}

func (c *releaseHostConvergence) serviceTiming(defaults serviceGateTiming) serviceGateTiming {
	if c.serviceOps != nil && c.serviceOps.timing != nil {
		return *c.serviceOps.timing
	}
	return defaults
}
