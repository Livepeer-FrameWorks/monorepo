package ansiblerun

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
)

// executeWithin runs body as the playbook and fails the test, instead of
// hanging it, when Execute has not returned after limit. A playbook blocked on
// its output ends when the test process does.
func executeWithin(ctx context.Context, t *testing.T, limit time.Duration, body string, opts ExecuteOptions) error {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "ansible-playbook")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake ansible-playbook: %v", err)
	}
	opts.Playbook, opts.Inventory = "playbook.yml", "inventory.yml"
	done := make(chan error, 1)
	go func() { done <- (&Executor{Binary: binary}).Execute(ctx, opts) }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("Execute did not return within %s", limit)
		return nil
	}
}

// A line longer than the outputers buffer must not stop the playbook or lose
// output: not the text around the line, the line itself or the recap.
func TestExecutorKeepsOutputAroundVeryLongLines(t *testing.T) {
	const length = 2_000_000
	longLine := "head -c 2000000 /dev/zero | tr '\\0' x"
	const before = "TASK [role : made-up task] ***\nchanged: [host1]\n"
	const recapText = "PLAY RECAP ***\nhost1 : ok=2 changed=1 unreachable=0 failed=0\n"
	for stream, redirect := range map[string]string{"stdout": "", "stderr": " >&2"} {
		for _, outputer := range []string{"default", "line", "recap"} {
			t.Run(outputer+" "+stream, func(t *testing.T) {
				var out lockedBuffer
				recap := &RecapOutputer{W: &out}
				opts := ExecuteOptions{}
				switch outputer {
				case "line":
					opts.Outputer = &LineOutputer{W: &out}
				case "recap":
					opts.Outputer = recap
				}
				body := "{ printf '" + strings.ReplaceAll(before, "\n", "\\n") + "'\n" + longLine + "\necho\n" +
					"printf '" + strings.ReplaceAll(recapText, "\n", "\\n") + "'; }" + redirect + "\n"
				if err := executeWithin(WithOutputWriter(t.Context(), &out), t, 20*time.Second, body, opts); err != nil {
					t.Fatalf("Execute: %.300s", err.Error())
				}
				got := out.String()
				if !strings.HasPrefix(got, before+"x") || !strings.HasSuffix(got, "x\n"+recapText) {
					t.Errorf("output lost the text around the long line (%d bytes)", len(got))
				}
				if want := len(before) + length + 1 + len(recapText); len(got) != want {
					t.Errorf("output has %d bytes, want %d", len(got), want)
				}
				if outputer == "recap" {
					if recap.Hosts["host1"].Changed != 1 || !slices.Equal(recap.Tasks(), []string{"made-up task"}) {
						t.Errorf("recap = %v, changed tasks = %v", recap.Hosts, recap.Tasks())
					}
				}
			})
		}
	}
}

var errWriter = errors.New("made-up write failure")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWriter }

// stubbornOutputer returns without reading anything.
type stubbornOutputer struct{ err error }

func (o stubbornOutputer) Print(context.Context, io.Reader, io.Writer, ...goansible_result.OptionsFunc) error {
	return o.err
}

// Whatever makes an outputer stop reading, the playbook runs to its end, its
// exit status and last output are kept, and the outputer's error is returned.
func TestExecutorFinishesPlaybookWhenOutputerStopsReading(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outputer goansible_result.ResultsOutputer
		want     error
	}{
		{"default writer fails", nil, errWriter},
		{"line writer fails", &LineOutputer{W: failingWriter{}}, errWriter},
		{"recap writer fails", &RecapOutputer{W: failingWriter{}}, errWriter},
		{"line outputer without a writer", &LineOutputer{}, nil},
		{"outputer fails without reading", stubbornOutputer{errOutputer}, errOutputer},
	} {
		for stream, redirect := range map[string]string{"stdout": "", "stderr": " >&2"} {
			for exit, exitCode := range map[string]int{"success": 0, "failure": 2} {
				t.Run(tc.name+" "+stream+" "+exit, func(t *testing.T) {
					marker := filepath.Join(t.TempDir(), "finished")
					body := "{ echo first-line\nhead -c 300000 /dev/zero | tr '\\0' '\\n'\necho last-line; }" + redirect +
						"\n: > '" + marker + "'\nexit 0\n"
					if exitCode != 0 {
						body = strings.Replace(body, "exit 0\n", "exit 2\n", 1)
					}
					err := executeWithin(WithOutputWriter(t.Context(), failingWriter{}), t, 5*time.Second, body, ExecuteOptions{Outputer: tc.outputer})
					if _, statErr := os.Stat(marker); statErr != nil {
						t.Errorf("the playbook did not run to its end: %v", statErr)
					}
					if tc.want != nil && !errors.Is(err, tc.want) {
						t.Errorf("error = %.300v, want it to wrap %v", err, tc.want)
					}
					if tc.want == nil && exitCode == 0 && err != nil {
						t.Errorf("error = %.300v, want none", err)
					}
					var exitErr *exec.ExitError
					if exitCode != 0 && (!errors.As(err, &exitErr) || exitErr.ExitCode() != exitCode) {
						t.Errorf("error = %.300v, want exit status %d", err, exitCode)
					}
					if err != nil && !strings.HasSuffix(err.Error(), "last-line") {
						t.Errorf("the error's output tail misses the playbook's last line")
					}
				})
			}
		}
	}
}

// Cancelling ends Execute even while a child of the playbook, such as an SSH
// connection, still holds its output open.
func TestExecutorCancellationDoesNotWaitForInheritedOutput(t *testing.T) {
	for _, tc := range []struct {
		name, child string
		outputer    goansible_result.ResultsOutputer
	}{
		{"silent child, default", "sleep 8", nil},
		{"silent child, recap", "sleep 8", &RecapOutputer{}},
		{"chatty child, failed writer", "i=0; while [ $i -lt 80 ]; do echo child-line; sleep 0.1; i=$((i + 1)); done", &LineOutputer{W: failingWriter{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(WithOutputWriter(t.Context(), io.Discard), time.Second)
			defer cancel()
			started := time.Now()
			err := executeWithin(ctx, t, 20*time.Second, "echo started\n{ "+tc.child+"; } &\nwait\n", ExecuteOptions{Outputer: tc.outputer})
			if elapsed := time.Since(started); elapsed > 6*time.Second {
				t.Errorf("Execute returned %s after it started, want soon after its one-second deadline", elapsed)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error = %v, want the deadline", err)
			}
		})
	}
}
