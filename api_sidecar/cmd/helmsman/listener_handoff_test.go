package main

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestTakesListenersFindsTheNameAnywhereInTheProgram(t *testing.T) {
	const part = 1 << 20
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"at the start":         {inheritedListenersEnv + strings.Repeat("x", part), true},
		"across two reads":     {strings.Repeat("x", part-5) + inheritedListenersEnv, true},
		"at the end":           {strings.Repeat("x", 2*part+7) + inheritedListenersEnv, true},
		"only part of it":      {strings.Repeat("x", part-5) + inheritedListenersEnv[1:], false},
		"an older program":     {strings.Repeat("x", part+1), false},
		"an empty replacement": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "helmsman")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := takesListeners(path); err != nil || got != tc.want {
				t.Errorf("takesListeners = %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}

// inherit puts a listening socket into the environment as replaceProcess does,
// and returns its port.
func inherit(t *testing.T, name string) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	file, err := lis.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fd, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(inheritedListenersEnv, name+"="+strconv.Itoa(fd))
	return strconv.Itoa(lis.Addr().(*net.TCPAddr).Port)
}

func TestInheritedListenerIsUsedForItsAddressOnly(t *testing.T) {
	port := inherit(t, "helmsman")
	handoff := takeInheritedListeners(logging.NewLogger())
	if value, set := os.LookupEnv(inheritedListenersEnv); set {
		t.Errorf("%s=%q is left for child processes", inheritedListenersEnv, value)
	}
	inherited := handoff.inherited["helmsman"]
	lis, err := handoff.listen("helmsman", "127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	if lis != inherited || inherited == nil {
		t.Error("the inherited socket was not used")
	}
	_ = lis.Close()

	oldPort := inherit(t, "helmsman")
	handoff = takeInheritedListeners(logging.NewLogger())
	lis, err = handoff.listen("helmsman", "127.0.0.1", "0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	if got := strconv.Itoa(lis.Addr().(*net.TCPAddr).Port); got == oldPort {
		t.Error("the socket of another port was used")
	}
	rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", oldPort))
	if err != nil {
		t.Fatalf("the unused inherited socket is still open: %v", err)
	}
	_ = rebound.Close()
}

// The new program would not learn of a stop the old one received, nor of a
// changed env file, which the supervisor reads.
func TestReplaceProcessLeavesAStopAndANewEnvFileToTheCaller(t *testing.T) {
	handoff := takeInheritedListeners(logging.NewLogger())
	if _, err := handoff.listen("helmsman", "127.0.0.1", "0"); err != nil {
		t.Fatal(err)
	}
	if err := handoff.hold(); err != nil {
		t.Fatal(err)
	}
	defer handoff.held[0].file.Close()
	defer handoff.bound[0].lis.Close()
	program := filepath.Join(t.TempDir(), "helmsman")
	if err := os.WriteFile(program, []byte("#!/bin/sh\n# "+inheritedListenersEnv+"\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stop := make(chan os.Signal, 1)
	stop <- syscall.SIGTERM

	startFile := handoff.envFile
	handoff.envFile = filepath.Join(t.TempDir(), "helmsman.env")
	if err := os.WriteFile(handoff.envFile, append([]byte("PORT=1\n"), handoff.startEnv...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := handoff.replaceProcess(program, stop); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("replaceProcess = %v, want the changed env file", err)
	}
	handoff.envFile = startFile
	if err := handoff.replaceProcess(program, stop); err == nil || !strings.Contains(err.Error(), "stopped by") {
		t.Errorf("replaceProcess = %v, want the stop", err)
	}
}
