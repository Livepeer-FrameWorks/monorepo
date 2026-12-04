package ansiblerun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	goansible_execute "github.com/apenella/go-ansible/v2/pkg/execute"
	goansible_exec "github.com/apenella/go-ansible/v2/pkg/execute/exec"
)

// A playbook must not outlive the command that started it. Cancelling the
// command's context kills ansible-playbook, but a command that dies without
// running any code (killed, or ended by SIGPIPE when its output pipe closes)
// cancels nothing, and ansible-playbook ignores a closed output pipe: it goes
// on changing hosts, and polling its async jobs, for a release nobody runs.
//
// Each playbook therefore gets a guard: a helper process reading a pipe whose
// write end only this process holds. The kernel closes that end however this
// process ends, the helper's read returns, and it ends the playbook.

// parentGuardScript waits for stdin to close, then ends process $1 if it is
// still the program named $2. It waits with the shell's own read, so the wait
// cannot end early because a helper program is missing or was killed.
const parentGuardScript = `while read -r _; do :; done; case "$(ps -o command= -p "$1" 2>/dev/null)" in *"$2"*) kill -TERM "$1" 2>/dev/null;; esac`

type parentGuard struct {
	helper *exec.Cmd
	held   *os.File
}

// startParentGuard guards the running process pid, a program named name. It
// returns nil when the guard cannot be started; the playbook then runs
// unguarded rather than not at all.
func startParentGuard(pid int, name string) *parentGuard {
	read, held, err := os.Pipe()
	if err != nil {
		return nil
	}
	// The helper belongs to no context: it must be there after every context of this process is gone.
	helper := exec.CommandContext(context.Background(), "/bin/sh", "-c", parentGuardScript, "sh", strconv.Itoa(pid), name)
	helper.Stdin = read
	startErr := helper.Start()
	_ = read.Close() //nolint:errcheck // the helper holds its own copy
	if startErr != nil {
		_ = held.Close() //nolint:errcheck // nothing reads the pipe
		return nil
	}
	return &parentGuard{helper: helper, held: held}
}

// stop ends the guard of a playbook that finished. The helper is killed
// before the pipe closes, so it never acts on the process id of a playbook
// that is already gone.
func (g *parentGuard) stop() {
	if g == nil {
		return
	}
	_ = g.helper.Process.Kill() //nolint:errcheck // a helper that already exited needs no kill
	_ = g.helper.Wait()         //nolint:errcheck // reaped for its process table entry only
	_ = g.held.Close()          //nolint:errcheck // ends the helper's reader
}

// guardedExec starts ansible-playbook the way go-ansible starts an os/exec
// command (inherited environment plus vars, run directory, this process's
// stdin) and guards it.
type guardedExec struct {
	vars map[string]string
	dir  string
}

func (e guardedExec) Command(name string, arg ...string) goansible_exec.Cmder {
	return e.CommandContext(context.Background(), name, arg...)
}

func (e guardedExec) CommandContext(ctx context.Context, name string, arg ...string) goansible_exec.Cmder {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.Env = append(os.Environ(), goansible_execute.EnvVars(e.vars).Environ()...)
	cmd.Dir = e.dir
	cmd.Stdin = os.Stdin
	return &guardedCmd{Cmd: cmd}
}

// guardedCmd is an os/exec command with a parent guard from Start to Wait.
type guardedCmd struct {
	*exec.Cmd
	guard *parentGuard
}

func (c *guardedCmd) Start() error {
	if err := c.Cmd.Start(); err != nil {
		return err
	}
	c.guard = startParentGuard(c.Process.Pid, filepath.Base(c.Path))
	return nil
}

func (c *guardedCmd) Wait() error {
	err := c.Cmd.Wait()
	c.guard.stop()
	return err
}

func (c *guardedCmd) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}
