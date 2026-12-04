package ansiblerun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const guardHelperEnv = "ANSIBLERUN_GUARD_HELPER"

// TestHelperProcessRunsPlaybook is the command of the guard tests: started as
// a child process, it runs a playbook through Execute until it is killed.
func TestHelperProcessRunsPlaybook(t *testing.T) {
	if os.Getenv(guardHelperEnv) != "1" {
		t.Skip("helper process of the parent guard tests")
	}
	executor := &Executor{Binary: os.Getenv("FAKE_PLAYBOOK")}
	_ = executor.Execute(context.Background(), ExecuteOptions{Playbook: "playbook.yml", Inventory: "inventory.yml"}) //nolint:errcheck // the test kills this process mid-run
}

// startPlaybookUnderHelper runs a stand-in ansible-playbook, which loops until
// signalled, under a helper process, and returns both once the playbook runs.
func startPlaybookUnderHelper(t *testing.T) (helper *exec.Cmd, playbookPID int) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "playbook.pid")
	playbook := filepath.Join(dir, "ansible-playbook")
	script := "#!/bin/sh\necho $$ > \"$PLAYBOOK_PID_FILE\"\nwhile :; do sleep 0.2; done\n"
	if err := os.WriteFile(playbook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	helper = exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperProcessRunsPlaybook$")
	helper.Env = append(os.Environ(), guardHelperEnv+"=1", "FAKE_PLAYBOOK="+playbook, "PLAYBOOK_PID_FILE="+pidFile)
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() {
		_ = helper.Process.Kill() //nolint:errcheck // already killed by the test
		_ = helper.Wait()         //nolint:errcheck // reaped only
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw, err := os.ReadFile(pidFile)
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && convErr == nil {
			playbookPID = pid
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the playbook never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() { _ = syscall.Kill(playbookPID, syscall.SIGKILL) }) //nolint:errcheck // gone already when the guard worked
	return helper, playbookPID
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// A command that is killed runs no cleanup, so nothing cancels its playbook.
// The playbook must end anyway: left running, it keeps changing hosts for a
// release nobody is watching.
func TestPlaybookDoesNotOutliveAKilledCommand(t *testing.T) {
	helper, playbookPID := startPlaybookUnderHelper(t)
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = helper.Wait() //nolint:errcheck // killed on purpose

	deadline := time.Now().Add(10 * time.Second)
	for !processGone(playbookPID) {
		if time.Now().After(deadline) {
			t.Fatalf("ansible-playbook (pid %d) still runs 10s after the command that started it was killed", playbookPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The guard of a finished playbook must not act on its process id afterwards:
// the id can belong to another process by then.
func TestParentGuardOfAFinishedPlaybookEndsNothing(t *testing.T) {
	bystander := exec.CommandContext(context.Background(), "/bin/sh", "-c", "while :; do sleep 0.2; done")
	if err := bystander.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = bystander.Process.Kill() //nolint:errcheck // test cleanup
		_ = bystander.Wait()         //nolint:errcheck // reaped only
	})
	// The guard watches the bystander as if it were a playbook that finished.
	guard := startParentGuard(bystander.Process.Pid, "sh")
	if guard == nil {
		t.Fatal("guard did not start")
	}
	guard.stop()
	time.Sleep(300 * time.Millisecond)
	if processGone(bystander.Process.Pid) {
		t.Fatal("stopping a guard ended the process it watched")
	}

	// A process that is not the guarded program is left alone when the pipe closes.
	guard = startParentGuard(bystander.Process.Pid, "ansible-playbook")
	if guard == nil {
		t.Fatal("guard did not start")
	}
	_ = guard.held.Close()  //nolint:errcheck // closing is the event under test
	_ = guard.helper.Wait() //nolint:errcheck // the helper exits after its read ends
	if processGone(bystander.Process.Pid) {
		t.Fatal("the guard ended a process that is not the program it guards")
	}
}
