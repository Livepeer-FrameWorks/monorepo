package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"frameworks/cli/pkg/orchestrator"
)

// Release dependency convergence applies the roles of managed dependencies in
// the order of their task types. The hosts of one type of agent or proxy
// converge in waves (runDependencyWaves); PostgreSQL instances and compose
// dependencies converge one host at a time. Their roles carry the
// safety of each change: vmagent, vmalert, and vmauth validate a changed
// config with -dryRun and reload it, restarting only for a new binary or unit;
// nginx and caddy test a changed config before they reload; chatwoot,
// listmonk, metabase, and grafana render their compose project and run
// compose up, which recreates only the containers whose config changed. The
// role's validation of a changed host must pass before a later wave, or the
// next host of its lane, starts.

func describeObservabilityConvergence(out io.Writer, tasks []*orchestrator.Task) {
	describeDependencyWaves(out, "vmagent, vmauth and vmalert, then Alertmanager and VictoriaMetrics, so callers present credentials before the servers require them (configs validated, then reloaded; a changed unit restarts), one type after the other, each on its first host alone, then on its other hosts together", tasks)
}

func describePostgresConvergence(out io.Writer, tasks []*orchestrator.Task) {
	describeDependencyConvergence(out, "PostgreSQL instances (a changed listener or server setting restarts the instance)", tasks)
}

func describeProxyConvergence(out io.Writer, tasks []*orchestrator.Task) {
	describeDependencyWaves(out, "control-plane nginx and caddy (config tested, then reloaded), one type after the other, each on its first host alone, then one host per cluster at a time", tasks)
}

func describeComposeDependencyConvergence(out io.Writer, tasks []*orchestrator.Task) {
	describeDependencyConvergence(out, "compose dependencies (compose up with the rendered config)", tasks)
}

func describeDependencyConvergence(out io.Writer, label string, tasks []*orchestrator.Task) {
	entries := make([]string, 0, len(tasks))
	for _, task := range tasks {
		entries = append(entries, task.Type+"@"+task.Host)
	}
	fmt.Fprintf(out, "     · %s, one host at a time: %s\n", label, strings.Join(entries, " -> "))
}

func describeDependencyWaves(out io.Writer, label string, tasks []*orchestrator.Task) {
	groups := dependencyTypeGroups(tasks)
	entries := make([]string, 0, len(groups))
	for _, group := range groups {
		hosts := make([]string, 0, len(group))
		for _, task := range group {
			hosts = append(hosts, task.Host)
		}
		entries = append(entries, group[0].Type+" on "+strings.Join(hosts, ", "))
	}
	fmt.Fprintf(out, "     · %s: %s\n", label, strings.Join(entries, " -> "))
}

// runObservabilityConvergence converges the hosts of one type together: a
// restarted agent or store delays metrics and alerts, and no request path
// waits for it.
func runObservabilityConvergence(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error {
	return c.runDependencyWaves(ctx, "Observability", tasks, rolloutTierOther, dryRun)
}

func runPostgresConvergence(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error {
	return c.runDependencyConvergence(ctx, "PostgreSQL instances", tasks, dryRun)
}

// runProxyConvergence converges one proxy per cluster at a time, so the other
// proxies of a cluster keep serving while one restarts.
func runProxyConvergence(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error {
	return c.runDependencyWaves(ctx, "Control-plane proxies", tasks, rolloutTierMedia, dryRun)
}

func runComposeDependencyConvergence(ctx context.Context, c *releaseHostConvergence, tasks []*orchestrator.Task, dryRun bool) error {
	return c.runDependencyConvergence(ctx, "Compose dependencies", tasks, dryRun)
}

// runDependencyConvergence converges each task in turn and stops at the first
// failure, leaving later hosts untouched.
func (c *releaseHostConvergence) runDependencyConvergence(ctx context.Context, label string, tasks []*orchestrator.Task, dryRun bool) error {
	out := c.cmd.OutOrStdout()
	fmt.Fprintf(out, "\n%s (%d host(s))\n", label, len(tasks))
	for _, task := range tasks {
		fmt.Fprintf(out, "  %s on %s\n", task.Type, task.Host)
		if err := c.convergeTask(ctx, task, dryRun, out); err != nil {
			return fmt.Errorf("%s on %s: %w", task.Type, task.Host, err)
		}
	}
	return nil
}

// dependencyTypeGroups splits a stage's tasks by type, in the order its stage
// lists them (releaseServiceStages), keeping the order of tasks within a type.
func dependencyTypeGroups(tasks []*orchestrator.Task) [][]*orchestrator.Task {
	byType := map[string][]*orchestrator.Task{}
	for _, task := range tasks {
		byType[task.Type] = append(byType[task.Type], task)
	}
	var groups [][]*orchestrator.Task
	for _, stage := range releaseServiceStages() {
		for _, taskType := range stage.taskTypes {
			if group := byType[taskType]; len(group) > 0 {
				groups = append(groups, group)
				delete(byType, taskType)
			}
		}
	}
	return groups
}

// runDependencyWaves converges one type after the other, across all clusters:
// a type's first host alone, so a change that breaks it stops there, then its
// other hosts in the waves of tier. The role's validation of each host is the
// gate, and a failed host leaves every host that has not started untouched.
func (c *releaseHostConvergence) runDependencyWaves(ctx context.Context, label string, tasks []*orchestrator.Task, tier rolloutTier, dryRun bool) error {
	out := c.cmd.OutOrStdout()
	fmt.Fprintf(out, "\n%s (%d host(s))\n", label, len(tasks))
	for _, group := range dependencyTypeGroups(tasks) {
		// The types before this one may have taken longer than their answers hold.
		if err := c.refreshSurvey(ctx, nil, group, dryRun); err != nil {
			return err
		}
		var hosts []string
		byHost := map[string][]*orchestrator.Task{}
		for _, task := range group {
			if len(byHost[task.Host]) == 0 {
				hosts = append(hosts, task.Host)
			}
			byHost[task.Host] = append(byHost[task.Host], task)
		}
		waves := buildHostConvergenceWaves(hosts,
			func(string) rolloutTier { return tier },
			func(host string) string { return rolloutCell(c.manifest, host) })
		if err := runRolloutWaves(ctx, out, waves, func(ctx context.Context, host string, hostOut io.Writer) error {
			for _, task := range byHost[host] {
				fmt.Fprintf(hostOut, "  %s on %s\n", task.Type, task.Host)
				if err := c.convergeTask(ctx, task, dryRun, hostOut); err != nil {
					return err
				}
			}
			return nil
		}, nil); err != nil {
			return fmt.Errorf("%s: %w", group[0].Type, err)
		}
	}
	return nil
}
