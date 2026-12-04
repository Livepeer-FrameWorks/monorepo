package provisioner

import (
	"context"
	"errors"
	"testing"

	"frameworks/cli/pkg/ssh"
)

// probeReply is what one command of a scripted host returns.
type probeReply struct {
	stdout   string
	exitCode int
	err      error
}

// probeRunner answers commands in order.
type probeRunner struct {
	replies []probeReply
	asked   int
}

func (r *probeRunner) Run(_ context.Context, command string) (*ssh.CommandResult, error) {
	reply := r.replies[r.asked]
	r.asked++
	return &ssh.CommandResult{Command: command, Stdout: reply.stdout, ExitCode: reply.exitCode}, reply.err
}

func (r *probeRunner) RunScript(ctx context.Context, script string) (*ssh.CommandResult, error) {
	return r.Run(ctx, script)
}

func (r *probeRunner) Upload(context.Context, ssh.UploadOptions) error { return nil }

func (r *probeRunner) Close() error { return nil }

// A role detector decides whether a node is installed and running from two
// commands. A command the host could not be asked (connection refused or
// reset) is no answer: reading it as "not installed" or "not running" would
// make the caller provision a healthy node.
func TestDetectByProbesReportsAnUnreachableHostAsAnError(t *testing.T) {
	refused := errors.New("ssh: connect to host 192.0.2.10 port 22: Connection refused")
	for _, tc := range []struct {
		name    string
		replies []probeReply
		want    string
		wantErr bool
	}{
		{
			name:    "running and installed",
			replies: []probeReply{{stdout: "RUNNING"}, {stdout: "EXISTS"}},
			want:    "exists running",
		},
		{
			name:    "installed and stopped",
			replies: []probeReply{{stdout: "NOT_RUNNING"}, {stdout: "EXISTS"}},
			want:    "exists stopped",
		},
		{
			// `test -x … && echo EXISTS` exits 1 on a host without the binary: the host answered.
			name:    "not installed",
			replies: []probeReply{{stdout: "NOT_RUNNING"}, {exitCode: 1, err: errors.New("exit status 1")}},
			want:    "absent stopped",
		},
		{
			name:    "the running probe did not reach the host",
			replies: []probeReply{{exitCode: 255, err: refused}, {stdout: "EXISTS"}},
			wantErr: true,
		},
		{
			name:    "the installed probe did not reach the host",
			replies: []probeReply{{stdout: "RUNNING"}, {exitCode: 255, err: refused}},
			wantErr: true,
		},
		{
			name:    "ssh could not start",
			replies: []probeReply{{exitCode: -1, err: errors.New("fork/exec ssh: resource temporarily unavailable")}, {stdout: "EXISTS"}},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := detectByProbes(context.Background(), &probeRunner{replies: tc.replies}, "running?", "installed?")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("state = %+v, want an error: the host did not answer", state)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			got := "absent"
			if state.Exists {
				got = "exists"
			}
			if state.Running {
				got += " running"
			} else {
				got += " stopped"
			}
			if got != tc.want {
				t.Fatalf("state = %s, want %s", got, tc.want)
			}
		})
	}
}
