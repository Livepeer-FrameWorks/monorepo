package server

import (
	"os"
	"slices"
	"testing"
)

func TestHandoffReachesOnlyTheReplacingProgram(t *testing.T) {
	const name = "SERVER_TEST_HANDOFF"
	if env := EnvWithHandoff(name, "main=7"); !slices.Contains(env, name+"=main=7") || len(env) != len(os.Environ())+1 {
		t.Fatal("the replacing program does not get this environment plus the handoff")
	}
	t.Setenv(name, "main=7")
	if got := TakeHandoff(name); got != "main=7" {
		t.Fatalf("took %q", got)
	}
	if _, set := os.LookupEnv(name); set {
		t.Fatal("child processes would inherit the handoff")
	}
}
