package cmd

import (
	"context"
	"errors"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func TestUnreachableHostsNamesOnlyTransportFailures(t *testing.T) {
	tracker := &unreachableHosts{}
	runnerFor := tracker.wrap(replyRunnerFor(func(host, _ string) (string, int) {
		switch host {
		case "regional-eu-1":
			return "", 255
		case "core-1":
			return "", 1
		}
		return "ok", 0
	}, nil))
	for _, name := range []string{"core-1", "regional-eu-1", "regional-us-1"} {
		runner, err := runnerFor(inventory.Host{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = runner.Run(context.Background(), "true") //nolint:errcheck // the tracker is under test
	}
	err := tracker.annotate(errors.New("network diagnostics found 2 problem(s)"))
	want := "network diagnostics found 2 problem(s); unreachable host(s): regional-eu-1"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if tracker.annotate(nil) != nil {
		t.Fatal("a clean run must stay clean")
	}
}
