//go:build linux

package main

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// dumpableChildEnv makes the test binary act as a Helmsman process that only
// runs the startup protection, reports its pid and dumpable flag, and then
// waits to be inspected.
const dumpableChildEnv = "HELMSMAN_TEST_DUMPABLE_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(dumpableChildEnv) == "1" {
		if err := hideProcessFromAccount(); err != nil {
			os.Exit(2)
		}
		dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
		if err != nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString(strconv.Itoa(os.Getpid()) + " " + strconv.Itoa(dumpable) + "\n")
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// MistServer runs under Helmsman's account. A process of that account may
// read another one's /proc/<pid>/environ and enter its mount namespace through
// /proc/<pid>/root unless that process is not dumpable; Helmsman marks itself
// so at startup.
func TestHelmsmanProcessIsNotDumpable(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), dumpableChildEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("child did not report its pid: %v", err)
	}
	pid, dumpable, _ := strings.Cut(strings.TrimSpace(line), " ")
	if dumpable != "0" {
		t.Fatalf("Helmsman's dumpable flag is %s after startup, want 0", dumpable)
	}

	// The files of a process that is not dumpable belong to root, whoever
	// runs it, and a process of its account may not read them.
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/"+pid+"/environ", &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 0 {
		t.Fatalf("/proc/%s/environ belongs to uid %d, want root", pid, st.Uid)
	}
	if os.Geteuid() != 0 {
		if _, err := os.ReadFile("/proc/" + pid + "/environ"); err == nil {
			t.Fatal("a process of the same account read Helmsman's environment")
		}
	}
	if got, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || got != 1 {
		t.Fatalf("the test process itself changed: dumpable=%d err=%v", got, err)
	}
}
