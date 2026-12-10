package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
)

// A replicated ClickHouse cluster turns on its Keeper identity and interserver
// credentials on every server at once. Turned on one server at a time, a
// server holding the identity creates Keeper nodes the others cannot read
// (their replication and inserts touching those nodes fail), and a replica
// presenting interserver credentials is refused by one with none configured.
// So an existing cluster converges with the credentials staged next to the
// config, then every server installs them into config.d within seconds of the
// others and reloads them without a restart, and a second pass enforces them:
// interserver requests without credentials are refused and Keeper nodes still
// open to anyone get the identity's ACL. A fresh cluster starts enforced.

// clickhouseAuthStageKey carries the stage into the clickhouse task render.
const clickhouseAuthStageKey = "clickhouse_auth_stage"

// clickhouseAuthReloadWait is how long activation waits for every server's
// config reloader (it polls every few seconds) to pick up the credentials
// before the enforcing pass refuses requests without them.
var clickhouseAuthReloadWait = 15 * time.Second

// clickhouseAuthRunner runs a shell script on a host; *ssh.Pool satisfies it.
type clickhouseAuthRunner interface {
	Run(ctx context.Context, cfg *ssh.ConnectionConfig, command string) (*ssh.CommandResult, error)
}

const clickhouseAuthSurveyScript = `S=; [ "$(id -u)" = 0 ] || S="sudo -n"
if $S test -f /etc/clickhouse-server/config.d/keeper-identity.xml; then echo "clickhouse-auth active"
elif $S test -x /usr/bin/clickhouse; then echo "clickhouse-auth inactive"
else echo "clickhouse-auth absent"; fi
`

// clickhouseAuthActivateScript installs the staged credentials, accepting
// requests without interserver credentials until the enforcing pass. A server
// that already has them active is left as it is.
const clickhouseAuthActivateScript = `set -e
S=; [ "$(id -u)" = 0 ] || S="sudo -n"
d=/etc/clickhouse-server/frameworks-auth
c=/etc/clickhouse-server/config.d
if $S test -f "$c/keeper-identity.xml"; then echo "clickhouse-auth already active"; exit 0; fi
if ! $S test -f "$d/keeper-identity.xml" || ! $S test -f "$d/interserver-introduce.xml"; then echo "clickhouse-auth not staged"; exit 3; fi
$S install -o clickhouse -g clickhouse -m 0640 "$d/interserver-introduce.xml" "$c/interserver-credentials.xml"
$S install -o clickhouse -g clickhouse -m 0640 "$d/keeper-identity.xml" "$c/keeper-identity.xml"
echo "clickhouse-auth activated"
`

// clickhouseAuthHosts lists the manifest's ClickHouse node hosts.
func clickhouseAuthHosts(manifest *inventory.Manifest) []string {
	ch := manifest.Infrastructure.ClickHouse
	if ch == nil || !ch.Enabled {
		return nil
	}
	seen := map[string]bool{}
	var hosts []string
	for _, node := range ch.Nodes {
		if node.Host == "" || seen[node.Host] {
			continue
		}
		seen[node.Host] = true
		hosts = append(hosts, node.Host)
	}
	sort.Strings(hosts)
	return hosts
}

// surveyClickHouseClusterAuth returns the stage every node of the cluster
// converges with: staged while any installed server has not activated the
// credentials, enforced otherwise (every server active, or none installed
// yet).
func surveyClickHouseClusterAuth(ctx context.Context, runner clickhouseAuthRunner, manifest *inventory.Manifest) (string, error) {
	states, err := forEachClickHouseHost(ctx, runner, manifest, clickhouseAuthSurveyScript)
	if err != nil {
		return "", err
	}
	for _, host := range clickhouseAuthHosts(manifest) {
		switch states[host] {
		case "active", "absent":
		case "inactive":
			return provisioner.ClickHouseAuthStaged, nil
		default:
			return "", fmt.Errorf("clickhouse on %s: unexpected credential state %q", host, states[host])
		}
	}
	return provisioner.ClickHouseAuthEnforced, nil
}

// activateClickHouseClusterAuth installs every installed server's staged
// credentials at once and waits for the servers to reload them.
func activateClickHouseClusterAuth(ctx context.Context, runner clickhouseAuthRunner, manifest *inventory.Manifest, out io.Writer) error {
	states, err := forEachClickHouseHost(ctx, runner, manifest, clickhouseAuthSurveyScript)
	if err != nil {
		return err
	}
	var targets []string
	for _, host := range clickhouseAuthHosts(manifest) {
		if states[host] == "inactive" {
			targets = append(targets, host)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	fmt.Fprintf(out, "  Activating the ClickHouse Keeper identity and interserver credentials on %s at once\n", strings.Join(targets, ", "))
	results, err := runOnClickHouseHosts(ctx, runner, manifest, targets, clickhouseAuthActivateScript)
	if err != nil {
		return err
	}
	for _, host := range targets {
		if results[host] != "activated" && results[host] != "already active" {
			return fmt.Errorf("clickhouse on %s: credentials %s", host, results[host])
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(clickhouseAuthReloadWait):
	}
	return nil
}

// enforceStagedClickHouseAuth activates the staged credentials on every
// server, then converges each ClickHouse task again, one at a time, to enforce
// them.
func enforceStagedClickHouseAuth(ctx context.Context, out io.Writer, tasks []*orchestrator.Task, converge func(*orchestrator.Task) error, runner clickhouseAuthRunner, manifest *inventory.Manifest, runtimeData map[string]any) error {
	if err := activateClickHouseClusterAuth(ctx, runner, manifest, out); err != nil {
		return fmt.Errorf("activate clickhouse credentials: %w", err)
	}
	runtimeData[clickhouseAuthStageKey] = provisioner.ClickHouseAuthEnforced
	for _, task := range tasks {
		if task.Type != "clickhouse" {
			continue
		}
		fmt.Fprintf(out, "  Enforcing the ClickHouse credentials on %s\n", task.Host)
		if err := converge(task); err != nil {
			return fmt.Errorf("enforce clickhouse credentials on %s: %w", task.Host, err)
		}
	}
	return nil
}

func forEachClickHouseHost(ctx context.Context, runner clickhouseAuthRunner, manifest *inventory.Manifest, script string) (map[string]string, error) {
	return runOnClickHouseHosts(ctx, runner, manifest, clickhouseAuthHosts(manifest), script)
}

// runOnClickHouseHosts runs script on every host concurrently and returns the
// text after "clickhouse-auth " on each host's last such line.
func runOnClickHouseHosts(ctx context.Context, runner clickhouseAuthRunner, manifest *inventory.Manifest, hosts []string, script string) (map[string]string, error) {
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results = map[string]string{}
		errs    []error
	)
	for _, name := range hosts {
		host, ok := manifest.GetHost(name)
		if !ok {
			return nil, fmt.Errorf("host %s not found in manifest", name)
		}
		wg.Add(1)
		go func(name string, host inventory.Host) {
			defer wg.Done()
			runCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			result, err := runner.Run(runCtx, sshConfigFor(host), script)
			mu.Lock()
			defer mu.Unlock()
			var stdout string
			if result != nil {
				stdout = result.Stdout
			}
			state := ""
			for line := range strings.SplitSeq(stdout, "\n") {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "clickhouse-auth "); ok {
					state = rest
				}
			}
			if err != nil && state == "" {
				errs = append(errs, fmt.Errorf("clickhouse on %s: %w", name, err))
				return
			}
			results[name] = state
		}(name, host)
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return results, nil
}
