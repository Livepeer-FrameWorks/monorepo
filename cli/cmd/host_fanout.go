package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

const (
	// hostReadParallelism bounds how many hosts a read-only multi-host command
	// probes at once.
	hostReadParallelism = 8
	// hostReadConnectTimeout is the SSH connect budget of a read-only probe. An
	// unreachable host costs this long instead of the 30 s provisioning budget.
	hostReadConnectTimeout = 10 * time.Second
)

// forEachHost runs probe for every item on at most hostReadParallelism
// goroutines and returns the results in item order, so one slow or
// unreachable host delays the command by its own probe only.
func forEachHost[T, R any](ctx context.Context, items []T, probe func(context.Context, T) R) []R {
	results := make([]R, len(items))
	sem := make(chan struct{}, hostReadParallelism)
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = probe(ctx, item)
		})
	}
	wg.Wait()
	return results
}

// hostReadSummary is the error a multi-host read returns when hosts failed:
// it names them and says whether any host answered. It is nil when none failed.
func hostReadSummary(what string, failed []string, total int) error {
	if len(failed) == 0 {
		return nil
	}
	if len(failed) == total {
		return fmt.Errorf("%s failed on every host (%d/%d): %s", what, len(failed), total, strings.Join(failed, ", "))
	}
	return fmt.Errorf("%s incomplete: %d of %d host(s) failed: %s", what, len(failed), total, strings.Join(failed, ", "))
}

// getReadRunner is getRunner with the read-only connect budget.
func getReadRunner(host inventory.Host, pool *ssh.Pool) (ssh.Runner, error) {
	if host.ExternalIP == "" || host.ExternalIP == "localhost" || host.ExternalIP == "127.0.0.1" {
		return ssh.NewLocalRunner(""), nil
	}
	return pool.Get(&ssh.ConnectionConfig{
		Address:  host.ExternalIP,
		Port:     22,
		User:     host.User,
		HostName: host.Name,
		Timeout:  hostReadConnectTimeout,
	})
}

// sshTransportFailed reports whether a Run failed to reach the host rather than
// the remote command exiting non-zero: OpenSSH exits 255 on a transport
// failure, and a process that never ran has a negative code.
func sshTransportFailed(result *ssh.CommandResult, err error) bool {
	if err == nil {
		return false
	}
	return result == nil || result.ExitCode < 0 || result.ExitCode == 255
}

// unreachableHosts records the hosts whose SSH transport failed during a
// multi-host read, so the command's summary can name them.
type unreachableHosts struct {
	mu    sync.Mutex
	names []string
}

// wrap returns runnerFor whose runners record a host when it cannot be
// reached: a connect error, or a Run that fails in transport.
func (u *unreachableHosts) wrap(runnerFor func(inventory.Host) (ssh.Runner, error)) func(inventory.Host) (ssh.Runner, error) {
	return func(host inventory.Host) (ssh.Runner, error) {
		runner, err := runnerFor(host)
		if err != nil {
			u.add(host.Name)
			return nil, err
		}
		return &unreachableRecorder{Runner: runner, host: host.Name, hosts: u}, nil
	}
}

func (u *unreachableHosts) add(name string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !slices.Contains(u.names, name) {
		u.names = append(u.names, name)
	}
}

// list returns the recorded hosts, sorted.
func (u *unreachableHosts) list() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := slices.Clone(u.names)
	slices.Sort(out)
	return out
}

// annotate appends the unreachable hosts to a command's failure summary.
func (u *unreachableHosts) annotate(err error) error {
	names := u.list()
	if err == nil || len(names) == 0 {
		return err
	}
	return fmt.Errorf("%w; unreachable host(s): %s", err, strings.Join(names, ", "))
}

type unreachableRecorder struct {
	ssh.Runner
	host  string
	hosts *unreachableHosts
}

func (r *unreachableRecorder) Run(ctx context.Context, command string) (*ssh.CommandResult, error) {
	result, err := r.Runner.Run(ctx, command)
	if sshTransportFailed(result, err) {
		r.hosts.add(r.host)
	}
	return result, err
}
