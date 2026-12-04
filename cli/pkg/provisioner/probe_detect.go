package provisioner

import (
	"context"
	"fmt"
	"strings"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/ssh"
)

// detectByProbes reads a service's state from two commands: runningProbe
// prints RUNNING or NOT_RUNNING, existsProbe prints EXISTS when the service is
// installed. A command the host answered with a non-zero exit is an answer
// ("no"); a command that never reached the host, or that ssh could not run,
// is an error, never "not installed": callers provision what a detector
// reports absent.
func detectByProbes(ctx context.Context, runner ssh.Runner, runningProbe, existsProbe string) (*detect.ServiceState, error) {
	running, err := probeOutput(ctx, runner, runningProbe)
	if err != nil {
		return nil, fmt.Errorf("probe whether the service runs: %w", err)
	}
	exists, err := probeOutput(ctx, runner, existsProbe)
	if err != nil {
		return nil, fmt.Errorf("probe whether the service is installed: %w", err)
	}
	return &detect.ServiceState{
		Exists:  strings.Contains(exists, "EXISTS"),
		Running: strings.Contains(running, "RUNNING") && !strings.Contains(running, "NOT_RUNNING"),
	}, nil
}

// sshFailureExitCode is what ssh itself exits with when it could not connect
// or authenticate.
const sshFailureExitCode = 255

// probeOutput runs command and returns what it printed. It returns an error
// only when the host did not answer: ssh failed (exit 255) or could not be
// run at all (no exit code).
func probeOutput(ctx context.Context, runner ssh.Runner, command string) (string, error) {
	result, err := runner.Run(ctx, command)
	if err == nil {
		if result == nil {
			return "", nil
		}
		return result.Stdout, nil
	}
	if result != nil && result.ExitCode > 0 && result.ExitCode != sshFailureExitCode {
		return result.Stdout, nil
	}
	return "", err
}
