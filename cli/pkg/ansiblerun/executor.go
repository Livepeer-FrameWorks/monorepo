package ansiblerun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"frameworks/cli/pkg/watchdog"

	goansible_execute "github.com/apenella/go-ansible/v2/pkg/execute"
	goansible_exec "github.com/apenella/go-ansible/v2/pkg/execute/exec"
	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
	goansible_playbook "github.com/apenella/go-ansible/v2/pkg/playbook"
)

// ExecuteOptions carries every knob the CLI needs to drive ansible-playbook.
//
// Orchestration concerns (which host, which version, which environment) are
// expressed as ExtraVars and Tags — never encoded in role defaults. Runtime
// concerns (SSH identity, become escalation, verbosity) are expressed as
// top-level fields mapped onto ansible-playbook's CLI flags by go-ansible v2.
type ExecuteOptions struct {
	// Playbook is the absolute path to the playbook YAML. Required.
	Playbook string

	// Inventory is the absolute path to an inventory file rendered by
	// InventoryRenderer (or supplied by the caller). Required.
	Inventory string

	// ExtraVars are written to a 0600 temp file and passed as
	// `--extra-vars=@file` so secrets do not appear in process arguments or
	// go-ansible's enriched failure output.
	ExtraVars map[string]any

	// Tags restricts the play to tasks tagged with any of these.
	Tags []string

	// SkipTags excludes tasks tagged with any of these.
	SkipTags []string

	// Limit restricts the play to a subset of hosts (Ansible limit pattern).
	Limit string

	// Check runs in --check mode (no state changes).
	Check bool

	// Diff shows --diff output alongside --check.
	Diff bool

	// Verbose selects -v..-vvvv. 0 is silent (default).
	Verbose int

	// PrivateKey is the SSH private key path. Left empty lets ~/.ssh/config
	// or ssh-agent decide — aligns with feedback_dont_override_local_config.
	PrivateKey string

	// User overrides the SSH user. Usually set per-host in inventory; leave
	// empty unless the caller is certain they want a play-wide override.
	User string

	// Become enables privilege escalation. BecomeUser optionally sets the
	// target (default: root).
	Become     bool
	BecomeUser string

	// WorkDir is the cwd of the ansible-playbook subprocess. Typically the
	// ansible/ tree root so ansible.cfg is picked up automatically.
	WorkDir string

	// EnvVars is merged into the subprocess environment. Values may be
	// secret: only the subprocess receives them, never go-ansible, which
	// would print them in its errors.
	EnvVars map[string]string

	// Outputer lets callers customize how stdout/stderr is rendered. Nil
	// means passthrough to the process's stdout/stderr.
	Outputer goansible_result.ResultsOutputer
}

// Executor is a thin wrapper around go-ansible v2's playbook.AnsiblePlaybookCmd
// + execute.DefaultExecute. It holds no state beyond the ansible-playbook
// binary path.
type Executor struct {
	// Binary overrides the ansible-playbook binary. Empty means the default
	// ("ansible-playbook" on PATH).
	Binary string
}

const ansibleFailureTailBytes = 64 * 1024

type tailWriter struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

type outputWriterKey struct{}

// WithOutputWriter routes the streamed ansible-playbook output of every
// Execute call made with the returned context (and no explicit Outputer) to w
// instead of the process stdout and stderr. Hosts converged in parallel use it
// to keep each host's output attributable. w must be safe for concurrent use.
func WithOutputWriter(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, outputWriterKey{}, w)
}

func outputWriterFrom(ctx context.Context) io.Writer {
	if ctx == nil {
		return nil
	}
	if w, ok := ctx.Value(outputWriterKey{}).(io.Writer); ok {
		return w
	}
	return nil
}

type tailCapturingOutputer struct {
	delegate goansible_result.ResultsOutputer
	tail     io.Writer
}

func (o *tailCapturingOutputer) Print(ctx context.Context, reader io.Reader, writer io.Writer, options ...goansible_result.OptionsFunc) error {
	return o.delegate.Print(ctx, io.TeeReader(reader, o.tail), writer, options...)
}

func newTailWriter(limit int) *tailWriter {
	return &tailWriter{limit: limit}
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.limit <= 0 {
		return len(p), nil
	}
	w.data = append(w.data, p...)
	if overflow := len(w.data) - w.limit; overflow > 0 {
		copy(w.data, w.data[overflow:])
		w.data = w.data[:w.limit]
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(append([]byte(nil), w.data...))
}

// NewExecutor returns an Executor that resolves ansible-playbook from PATH.
// It errors out loudly if the binary is missing — this is the CLI's single
// preflight point for the Ansible runtime dependency.
func NewExecutor() (*Executor, error) {
	if _, err := exec.LookPath("ansible-playbook"); err != nil {
		return nil, fmt.Errorf("ansible-playbook not found on PATH: %w", err)
	}
	return &Executor{}, nil
}

// Execute runs the playbook. It returns a non-nil error if any host failed or
// was unreachable, or if the subprocess itself couldn't be started. Callers
// MUST treat a non-nil error as a failed apply — no partial-success masking.
func (e *Executor) Execute(ctx context.Context, opts ExecuteOptions) error {
	if opts.Playbook == "" {
		return errors.New("ansiblerun: Playbook is required")
	}
	if opts.Inventory == "" {
		return errors.New("ansiblerun: Inventory is required")
	}

	extraVarsFile, cleanup, err := writeExtraVarsFile(opts.ExtraVars)
	if err != nil {
		return err
	}
	defer cleanup()

	playOpts := &goansible_playbook.AnsiblePlaybookOptions{
		Inventory:     opts.Inventory,
		ExtraVarsFile: extraVarsFile,
		Tags:          strings.Join(opts.Tags, ","),
		SkipTags:      strings.Join(opts.SkipTags, ","),
		Limit:         opts.Limit,
		Check:         opts.Check,
		Diff:          opts.Diff,
		PrivateKey:    opts.PrivateKey,
		User:          opts.User,
		Become:        opts.Become,
		BecomeUser:    opts.BecomeUser,
	}
	applyVerbosity(playOpts, opts.Verbose)

	cmdOpts := []goansible_playbook.AnsiblePlaybookOptionsFunc{
		goansible_playbook.WithPlaybooks(opts.Playbook),
		goansible_playbook.WithPlaybookOptions(playOpts),
	}
	if e.Binary != "" {
		cmdOpts = append(cmdOpts, goansible_playbook.WithBinary(e.Binary))
	}
	cmd := goansible_playbook.NewAnsiblePlaybookCmd(cmdOpts...)

	exitCause := &exitCauseCapture{}
	execOpts := []goansible_execute.ExecuteOptions{
		goansible_execute.WithCmd(cmd),
		goansible_execute.WithErrorEnrich(exitCause),
	}
	if opts.WorkDir != "" {
		execOpts = append(execOpts, goansible_execute.WithCmdRunDir(opts.WorkDir))
	}
	if len(opts.EnvVars) > 0 {
		execOpts = append(execOpts, goansible_execute.WithExecutable(envExec{vars: opts.EnvVars}))
	}
	failureTail := newTailWriter(ansibleFailureTailBytes)
	// Under a watchdog context every output line (task, loop item, recap) counts as progress, so a playbook is
	// bounded by silence rather than by its total run time.
	observed := io.Writer(failureTail)
	if progress := watchdog.WriterFrom(ctx); progress != nil {
		observed = io.MultiWriter(failureTail, progress)
	}
	if opts.Outputer != nil {
		execOpts = append(execOpts, goansible_execute.WithOutput(&tailCapturingOutputer{
			delegate: opts.Outputer,
			tail:     observed,
		}))
	} else {
		stdout, stderr := io.Writer(os.Stdout), io.Writer(os.Stderr)
		if w := outputWriterFrom(ctx); w != nil {
			stdout, stderr = w, w
		}
		execOpts = append(execOpts,
			goansible_execute.WithWrite(io.MultiWriter(stdout, observed)),
			goansible_execute.WithWriteError(io.MultiWriter(stderr, observed)),
		)
	}
	runner := goansible_execute.NewDefaultExecute(execOpts...)

	if err := runner.Execute(ctx); err != nil {
		// go-ansible's error for a failed command carries free-form text about
		// the run and does not unwrap, so a failed or cancelled play reports
		// its typed cause instead. The remaining failures (the command did not
		// start, its output could not be read) have no other cause to report.
		switch {
		case exitCause.err != nil:
			err = exitCause.err
		case ctx.Err() != nil:
			err = fmt.Errorf("ansible-playbook cancelled: %w", ctx.Err())
		}
		err = fmt.Errorf("playbook %s: %w", opts.Playbook, err)
		if strings.TrimSpace(failureTail.String()) == "" {
			return err
		}
		return fmt.Errorf("%w\n\nAnsible output tail:\n%s", err, strings.TrimSpace(failureTail.String()))
	}
	return nil
}

// envExec starts commands with vars added to the inherited environment.
type envExec struct {
	vars map[string]string
}

func (e envExec) Command(name string, arg ...string) goansible_exec.Cmder {
	return e.CommandContext(context.Background(), name, arg...)
}

func (e envExec) CommandContext(ctx context.Context, name string, arg ...string) goansible_exec.Cmder {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.Env = append(os.Environ(), goansible_execute.EnvVars(e.vars).Environ()...)
	return cmd
}

// exitCauseCapture keeps the cause of a failed command: the process exit error
// wrapped in ansible-playbook's meaning of its exit code.
type exitCauseCapture struct {
	err error
}

func (c *exitCauseCapture) Enrich(err error) error {
	c.err = goansible_playbook.NewAnsiblePlaybookErrorEnrich().Enrich(err)
	return c.err
}

func applyVerbosity(opts *goansible_playbook.AnsiblePlaybookOptions, level int) {
	switch {
	case level >= 4:
		opts.VerboseVVVV = true
	case level == 3:
		opts.VerboseVVV = true
	case level == 2:
		opts.VerboseVV = true
	case level == 1:
		opts.VerboseV = true
	}
}

func writeExtraVarsFile(vars map[string]any) ([]string, func(), error) {
	if len(vars) == 0 {
		return nil, func() {}, nil
	}
	f, err := os.CreateTemp("", "frameworks-ansible-vars-*.json")
	if err != nil {
		return nil, nil, fmt.Errorf("ansiblerun: create extra-vars file: %w", err)
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }
	if err := os.Chmod(path, 0o600); err != nil {
		_ = f.Close()
		cleanup()
		return nil, nil, fmt.Errorf("ansiblerun: secure extra-vars file: %w", err)
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(vars); err != nil {
		_ = f.Close()
		cleanup()
		return nil, nil, fmt.Errorf("ansiblerun: write extra-vars file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("ansiblerun: close extra-vars file: %w", err)
	}
	return []string{"@" + path}, cleanup, nil
}

// Preview returns the argv that Execute would run without running it. Useful
// for --dry-run-of-the-wrapper diagnostics and for surfacing the full command
// line on failures (feedback_suspect_wrapper_before_env).
func (e *Executor) Preview(opts ExecuteOptions) ([]string, error) {
	playOpts := &goansible_playbook.AnsiblePlaybookOptions{
		Inventory:  opts.Inventory,
		Tags:       strings.Join(opts.Tags, ","),
		SkipTags:   strings.Join(opts.SkipTags, ","),
		Limit:      opts.Limit,
		Check:      opts.Check,
		Diff:       opts.Diff,
		PrivateKey: opts.PrivateKey,
		User:       opts.User,
		Become:     opts.Become,
		BecomeUser: opts.BecomeUser,
	}
	if len(opts.ExtraVars) > 0 {
		playOpts.ExtraVarsFile = []string{"@<extra-vars-file>"}
	}
	applyVerbosity(playOpts, opts.Verbose)

	cmdOpts := []goansible_playbook.AnsiblePlaybookOptionsFunc{
		goansible_playbook.WithPlaybooks(opts.Playbook),
		goansible_playbook.WithPlaybookOptions(playOpts),
	}
	if e.Binary != "" {
		cmdOpts = append(cmdOpts, goansible_playbook.WithBinary(e.Binary))
	}
	cmd := goansible_playbook.NewAnsiblePlaybookCmd(cmdOpts...)
	return cmd.Command()
}
