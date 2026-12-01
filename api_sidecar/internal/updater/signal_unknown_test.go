package updater

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// putCommands makes shell scripts the only commands on the path. Each one adds
// its name to the returned file when it runs. No real process is signaled.
func putCommands(t *testing.T, scripts map[string]string) (ran func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "ran")
	for name, script := range scripts {
		content := "#!/bin/sh\necho " + name + " >>'" + log + "'\n" + script + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return func() string {
		content, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(content)), " ")
	}
}

// hangs stands for a command that has sent the signal and does not end.
const hangs = "while :; do /bin/sleep 1; done"

// noMainProcess is a systemctl that knows no main process, and succeeds.
const noMainProcess = "echo 0"

func TestSignalMistSaysWhetherMistCanHaveTheSignal(t *testing.T) {
	cases := []struct {
		name         string
		scripts      map[string]string
		wantRan      string
		wantErr      bool
		wantNotSent  bool
		shortTimeout bool
	}{
		{name: "no main process, pkill sends it", scripts: map[string]string{"systemctl": noMainProcess, "pkill": "exit 0"}, wantRan: "systemctl pkill"},
		{name: "main process cannot be read, pkill sends it", scripts: map[string]string{"systemctl": "exit 1", "pkill": "exit 0"}, wantRan: "systemctl pkill"},
		{name: "main process is not Mist, pkill sends it", scripts: map[string]string{"systemctl": "echo " + strconv.Itoa(os.Getpid()), "pkill": "exit 0"}, wantRan: "systemctl pkill"},
		{name: "main process has ended, pkill sends it", scripts: map[string]string{"systemctl": "echo 2147483646", "pkill": "exit 0"}, wantRan: "systemctl pkill"},
		{name: "only systemctl kill sends it", scripts: map[string]string{"systemctl": noMainProcess, "pkill": "exit 1"}, wantRan: "systemctl pkill systemctl"},
		{name: "systemctl kill fails", scripts: map[string]string{"systemctl": "[ \"$1\" = show ] && echo 0 && exit 0; exit 1", "pkill": "exit 1"}, wantRan: "systemctl pkill systemctl", wantErr: true},
		{name: "pkill hangs", scripts: map[string]string{"systemctl": noMainProcess, "pkill": hangs}, wantRan: "systemctl pkill", wantErr: true, shortTimeout: true},
		{name: "pkill fails otherwise", scripts: map[string]string{"pkill": "exit 3"}, wantRan: "pkill", wantErr: true},
		{name: "only pkill, which finds nothing", scripts: map[string]string{"pkill": "exit 1"}, wantRan: "pkill", wantErr: true, wantNotSent: true},
		{name: "no command exists", wantErr: true, wantNotSent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := putCommands(t, tc.scripts)
			limit := 20 * time.Second
			if tc.shortTimeout {
				limit = 500 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			started := time.Now()
			err := systemdController{}.SignalMistUSR1(ctx)
			if (err != nil) != tc.wantErr || errors.Is(err, errMistNotSignaled) != tc.wantNotSent {
				t.Errorf("err = %v, want error %v, not signaled %v", err, tc.wantErr, tc.wantNotSent)
			}
			if got := ran(); got != tc.wantRan {
				t.Errorf("ran %q, want %q", got, tc.wantRan)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
		})
	}
}

// Mist may have the signal, so the new files stay for its reload, and it gets
// no second signal.
func TestMistFilesStayWhenItIsUnknownWhetherMistWasSignaled(t *testing.T) {
	for name, script := range map[string]string{"hangs after the signal": hangs, "is killed": "kill -KILL $$"} {
		t.Run(name, func(t *testing.T) {
			original := mistSignalTimeout
			t.Cleanup(func() { mistSignalTimeout = original })
			mistSignalTimeout = time.Second
			ran := putCommands(t, map[string]string{"pkill": script})
			t.Cleanup(SetServiceControllerForTest(systemdController{}))
			installed, err := installMistTree(t, context.Background())
			if err != nil || installed != "new" || ran() != "pkill" {
				t.Errorf("err %v with %q installed after %q; want the new files and one command", err, installed, ran())
			}
		})
	}
}

func TestMistFilesGoBackWhenMistWasNotSignaled(t *testing.T) {
	putCommands(t, nil)
	t.Cleanup(SetServiceControllerForTest(systemdController{}))
	installed, err := installMistTree(t, context.Background())
	if !errors.Is(err, errMistNotSignaled) || installed != "old" {
		t.Errorf("err %v with %q installed; want the old files", err, installed)
	}
}

// Without rights over the unit, the main process is signaled directly, and
// nothing else is tried. The process here only stands in for MistController.
func TestSignalMistSignalsTheMainProcessOfTheUnit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd needs Linux")
	}
	received := make(chan os.Signal, 2)
	signal.Notify(received, syscall.SIGUSR1)
	t.Cleanup(func() { signal.Stop(received) })
	pid := strconv.Itoa(os.Getpid())
	originalRoot := mainProcessProcRoot
	t.Cleanup(func() { mainProcessProcRoot = originalRoot })
	mainProcessProcRoot = t.TempDir()
	if err := os.Mkdir(filepath.Join(mainProcessProcRoot, pid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainProcessProcRoot, pid, "comm"), []byte("MistController\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran := putCommands(t, map[string]string{
		"systemctl": "[ \"$1\" = show ] && echo " + pid + " && exit 0; exit 1",
		"pkill":     "exit 0",
	})

	if err := (systemdController{}).SignalMistUSR1(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the main process got no signal")
	}
	if got := ran(); got != "systemctl" {
		t.Errorf("ran %q, want only the command that reads the main process", got)
	}
}
