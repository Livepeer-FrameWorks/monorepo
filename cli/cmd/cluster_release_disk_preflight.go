package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/ssh"
)

const (
	gibibyte = 1 << 30
	// releaseStagingProbeTimeout bounds the answer of one host.
	releaseStagingProbeTimeout = 30 * time.Second
	// releaseStagingProbe prints "<path> <free KiB> <mount point>" per staging
	// directory. A directory the release has yet to create is judged by /.
	releaseStagingProbe = `for p in /tmp /opt; do d="$p"; [ -d "$d" ] || d=/; df -Pk "$d" | awk -v p="$p" 'NR==2 {print p, $4, $6}'; done`
)

// releaseStagingNeeds is the free space a release needs where the roles put
// files: they download archives to /tmp and unpack them under /opt.
var releaseStagingNeeds = []struct {
	path  string
	bytes uint64
}{
	{path: "/tmp", bytes: 1 * gibibyte},
	{path: "/opt", bytes: 2 * gibibyte},
}

// releaseHostCommandFn runs one read-only command on a host and returns its
// output. Tests substitute it.
var releaseHostCommandFn = func(ctx context.Context, pool *ssh.Pool, host inventory.Host, command string) (string, error) {
	result, err := pool.Run(ctx, sshConfigFor(host), command)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("exit %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return result.Stdout, nil
}

// releaseStagingHosts lists the hosts the release writes to, in name order.
func releaseStagingHosts(manifest *inventory.Manifest, services []string, steps []releaseHostConvergenceStep, pinned []*orchestrator.Task) []inventory.Host {
	byName := map[string]inventory.Host{}
	add := func(name string) {
		if host, ok := manifest.GetHost(name); ok {
			host.Name = name
			byName[name] = host
		}
	}
	for _, step := range steps {
		if step.Kind == releaseHostStepNodeBaseline {
			add(step.Label)
		}
		if step.Task != nil {
			add(step.Task.Host)
		}
	}
	for _, task := range pinned {
		add(task.Host)
	}
	for _, service := range services {
		hosts, _ := resolveUpgradeHosts(manifest, service)
		for _, host := range hosts {
			add(host.Name)
		}
	}
	hosts := make([]inventory.Host, 0, len(byName))
	for _, host := range byName {
		hosts = append(hosts, host)
	}
	slices.SortFunc(hosts, func(a, b inventory.Host) int { return strings.Compare(a.Name, b.Name) })
	return hosts
}

// checkReleaseStagingSpace asks every host at once for the free space of its
// staging directories and returns one error naming each host that is short or
// did not answer.
func checkReleaseStagingSpace(ctx context.Context, out io.Writer, hosts []inventory.Host, run func(context.Context, inventory.Host, string) (string, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	problems := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			probeCtx, cancel := context.WithTimeout(ctx, releaseStagingProbeTimeout)
			defer cancel()
			answer, err := run(probeCtx, host, releaseStagingProbe)
			if err == nil {
				err = judgeReleaseStagingSpace(answer)
			} else {
				err = fmt.Errorf("free space could not be read: %w", err)
			}
			if err != nil {
				problems[i] = fmt.Errorf("%s: %w", host.Name, err)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(problems...); err != nil {
		return fmt.Errorf("not enough disk space to stage the release, or it could not be checked; nothing was changed:\n%w", err)
	}
	ux.Success(out, fmt.Sprintf("Disk space for staging the release is free on %d host(s)", len(hosts)))
	return nil
}

// judgeReleaseStagingSpace compares a probe's answer with releaseStagingNeeds.
// Directories on one filesystem need their space together.
func judgeReleaseStagingSpace(answer string) error {
	type filesystem struct {
		free, need uint64
		paths      []string
	}
	mounts := map[string]*filesystem{}
	var order []string
	for _, need := range releaseStagingNeeds {
		found := false
		for line := range strings.Lines(answer) {
			fields := strings.Fields(line)
			if len(fields) != 3 || fields[0] != need.path {
				continue
			}
			freeKiB, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				break
			}
			found = true
			mount := mounts[fields[2]]
			if mount == nil {
				mount = &filesystem{free: freeKiB * 1024}
				mounts[fields[2]] = mount
				order = append(order, fields[2])
			}
			mount.need += need.bytes
			mount.paths = append(mount.paths, need.path)
			break
		}
		if !found {
			return fmt.Errorf("free space of %s could not be read", need.path)
		}
	}
	var short []string
	gib := func(bytes uint64) string { return fmt.Sprintf("%.1f GiB", float64(bytes)/gibibyte) }
	for _, name := range order {
		if mount := mounts[name]; mount.free < mount.need {
			short = append(short, fmt.Sprintf("%s has %s free and needs %s for %s, %s short",
				name, gib(mount.free), gib(mount.need), strings.Join(mount.paths, " and "), gib(mount.need-mount.free)))
		}
	}
	if len(short) > 0 {
		return errors.New(strings.Join(short, "; "))
	}
	return nil
}
