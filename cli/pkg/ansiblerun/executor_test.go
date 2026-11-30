package ansiblerun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/watchdog"

	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
)

func TestWriteExtraVarsFileUsesPrivateAtFile(t *testing.T) {
	files, cleanup, err := writeExtraVarsFile(map[string]any{
		"secret": "not-on-command-line",
	})
	if err != nil {
		t.Fatalf("writeExtraVarsFile: %v", err)
	}
	defer cleanup()

	if len(files) != 1 || !strings.HasPrefix(files[0], "@") {
		t.Fatalf("files = %#v, want one @file", files)
	}
	path := strings.TrimPrefix(files[0], "@")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat extra vars file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 0600", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read extra vars file: %v", err)
	}
	if !strings.Contains(string(raw), "not-on-command-line") {
		t.Fatalf("extra vars content missing value: %s", raw)
	}
}

func TestTailWriterRetainsBoundedSuffix(t *testing.T) {
	w := newTailWriter(5)
	if _, err := w.Write([]byte("abc")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Write([]byte("defg")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := w.String(); got != "cdefg" {
		t.Fatalf("tail = %q, want %q", got, "cdefg")
	}
}

func TestTailWriterSupportsConcurrentStreams(t *testing.T) {
	w := newTailWriter(1024)
	var wg sync.WaitGroup
	for _, line := range []string{"stdout\n", "stderr\n"} {
		line := line
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = w.Write([]byte(line))
		}()
	}
	wg.Wait()
	got := w.String()
	if !strings.Contains(got, "stdout\n") || !strings.Contains(got, "stderr\n") {
		t.Fatalf("tail did not retain both streams: %q", got)
	}
}

func TestExecutorIncludesOutputTailOnFailure(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "ansible-playbook")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho stdout-detail\necho stderr-detail >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}

	err := (&Executor{Binary: binary}).Execute(context.Background(), ExecuteOptions{
		Playbook:  filepath.Join(dir, "playbook.yml"),
		Inventory: filepath.Join(dir, "inventory.yml"),
	})
	if err == nil {
		t.Fatal("expected command failure")
	}
	for _, detail := range []string{"Ansible output tail:", "stdout-detail", "stderr-detail"} {
		if !strings.Contains(err.Error(), detail) {
			t.Fatalf("error missing %q: %v", detail, err)
		}
	}
}

// errorChainText renders err and every error it wraps in each format a caller
// could print.
func errorChainText(err error) string {
	if err == nil {
		return ""
	}
	text := fmt.Sprintf("%s\n%v\n%+v\n%#v\n", err, err, err, err)
	if contextual, ok := err.(interface{ ErrorWithContext() string }); ok {
		text += contextual.ErrorWithContext()
	}
	text += errorChainText(errors.Unwrap(err))
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, wrapped := range joined.Unwrap() {
			text += errorChainText(wrapped)
		}
	}
	return text
}

var errOutputer = errors.New("made-up outputer failure")

// failingOutputer fails once the playbook has written all its output.
type failingOutputer struct{}

func (failingOutputer) Print(_ context.Context, reader io.Reader, _ io.Writer, _ ...goansible_result.OptionsFunc) error {
	_, _ = io.Copy(io.Discard, reader)
	return errOutputer
}

// The playbook receives the caller's environment values, and no failure prints
// them: not the returned error, not an error it wraps.
func TestExecutorErrorsOmitEnvironmentValues(t *testing.T) {
	const name, value = "MADE_UP_ACCESS_KEY", "made-up-env-value-7f3a"
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write fake ansible-playbook: %v", err)
		}
		return path
	}
	record := "printf '%s|%s' \"$" + name + "\" \"$PWD\" > '" + seen + "'\n"
	failing := script("failing", record+"echo failed-task-detail\nexit 2\n")
	quiet := script("quiet", record+"exit 4\n")
	hanging := script("hanging", record+"exec sleep 30\n")
	succeeding := script("succeeding", record+"echo play-output\n")
	playbook := filepath.Join(dir, "site-playbook.yml")
	workDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		desc     string
		binary   string
		starts   bool
		timeout  time.Duration
		outputer goansible_result.ResultsOutputer
		exitCode int
		is       error
		want     []string
	}{
		{desc: "failed play with output", binary: failing, starts: true, exitCode: 2, want: []string{"exit status 2", "one or more host failed", "Ansible output tail:", "failed-task-detail"}},
		{desc: "failed play with a custom outputer", binary: failing, starts: true, outputer: &RecapOutputer{}, exitCode: 2, want: []string{"exit status 2", "failed-task-detail"}},
		{desc: "failed play without output", binary: quiet, starts: true, exitCode: 4, want: []string{"exit status 4"}},
		{desc: "cancelled play", binary: hanging, starts: true, timeout: 2 * time.Second, is: context.DeadlineExceeded, want: []string{"deadline exceeded"}},
		{desc: "output that cannot be processed", binary: succeeding, outputer: failingOutputer{}, want: []string{errOutputer.Error()}},
		{desc: "missing binary", binary: filepath.Join(dir, "absent"), want: []string{"no such file"}},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			_ = os.Remove(seen)
			ctx := WithOutputWriter(t.Context(), io.Discard)
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			err := (&Executor{Binary: tc.binary}).Execute(ctx, ExecuteOptions{
				Playbook:  playbook,
				Inventory: filepath.Join(dir, "inventory.yml"),
				WorkDir:   workDir,
				EnvVars:   map[string]string{name: value},
				Outputer:  tc.outputer,
			})
			if err == nil {
				t.Fatal("expected command failure")
			}
			if tc.starts {
				got, readErr := os.ReadFile(seen)
				if readErr != nil || string(got) != value+"|"+workDir {
					t.Fatalf("playbook saw %q (%v), want the caller's environment value and working directory", got, readErr)
				}
			}
			if text := errorChainText(err); strings.Contains(text, value) {
				t.Errorf("error chain contains the environment value:\n%s", text)
			}
			for _, want := range append(tc.want, playbook) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error missing %q: %v", want, err)
				}
			}
			if tc.exitCode != 0 {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != tc.exitCode {
					t.Errorf("errors.As found exit error %v, want exit code %d", exitErr, tc.exitCode)
				}
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("errors.Is(err, %v) = false: %v", tc.is, err)
			}
		})
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestExecutorStreamsToContextOutputWriter(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "ansible-playbook")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho play-output\necho play-error >&2\n"), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}

	var out lockedBuffer
	ctx := WithOutputWriter(context.Background(), &out)
	if err := (&Executor{Binary: binary}).Execute(ctx, ExecuteOptions{
		Playbook:  filepath.Join(dir, "playbook.yml"),
		Inventory: filepath.Join(dir, "inventory.yml"),
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, want := range []string{"play-output", "play-error"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("context writer missing %q: %q", want, out.String())
		}
	}
}

// Under a watchdog context a playbook that keeps printing runs past the stall window, and one that goes silent is
// cancelled with the stall as the cause.
func TestExecutorOutputFeedsWatchdog(t *testing.T) {
	dir := t.TempDir()
	chatty := filepath.Join(dir, "chatty")
	script := "#!/bin/sh\nfor i in 1 2 3 4 5 6 7 8; do echo \"TASK [step $i]\"; sleep 0.2; done\n"
	if err := os.WriteFile(chatty, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}
	silent := filepath.Join(dir, "silent")
	if err := os.WriteFile(silent, []byte("#!/bin/sh\necho \"TASK [last task]\"\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}
	opts := ExecuteOptions{Playbook: filepath.Join(dir, "playbook.yml"), Inventory: filepath.Join(dir, "inventory.yml")}

	ctx, w := watchdog.Start(WithOutputWriter(context.Background(), io.Discard), "chatty playbook", time.Second)
	defer w.Stop()
	if err := (&Executor{Binary: chatty}).Execute(ctx, opts); err != nil {
		t.Fatalf("playbook printing every 200ms under a one-second stall window failed: %v", w.Err(err))
	}

	ctx, w = watchdog.Start(WithOutputWriter(context.Background(), io.Discard), "silent playbook", time.Second)
	defer w.Stop()
	started := time.Now()
	err := w.Err((&Executor{Binary: silent}).Execute(ctx, opts))
	if err == nil {
		t.Fatal("silent playbook passed under a one-second stall window")
	}
	if time.Since(started) > 4*time.Second {
		t.Fatalf("silent playbook ran %s; the watchdog did not stop it", time.Since(started))
	}
	if !strings.Contains(err.Error(), "silent playbook stalled") || !strings.Contains(err.Error(), "TASK [last task]") {
		t.Fatalf("stall error %q does not name the playbook and its last task", err)
	}
}

func TestExecutorIncludesOutputTailWithCustomOutputer(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "ansible-playbook")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho failed-task-detail\nexit 2\n"), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}

	err := (&Executor{Binary: binary}).Execute(context.Background(), ExecuteOptions{
		Playbook:  filepath.Join(dir, "playbook.yml"),
		Inventory: filepath.Join(dir, "inventory.yml"),
		Outputer:  &RecapOutputer{},
	})
	if err == nil {
		t.Fatal("expected command failure")
	}
	if !strings.Contains(err.Error(), "Ansible output tail:") || !strings.Contains(err.Error(), "failed-task-detail") {
		t.Fatalf("custom outputer failure omitted Ansible details: %v", err)
	}
}

func TestPreviewDoesNotRenderExtraVarsValues(t *testing.T) {
	exec := &Executor{}
	argv, err := exec.Preview(ExecuteOptions{
		Playbook:  "/tmp/playbook.yml",
		Inventory: "/tmp/inventory.yml",
		ExtraVars: map[string]any{
			"secret": "do-not-render",
		},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	cmd := strings.Join(argv, " ")
	if strings.Contains(cmd, "do-not-render") {
		t.Fatalf("preview leaked extra vars value: %s", cmd)
	}
	if !strings.Contains(cmd, "--extra-vars=@<extra-vars-file>") {
		t.Fatalf("preview did not show vars-file shape: %s", cmd)
	}
}
