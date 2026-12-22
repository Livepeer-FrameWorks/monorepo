package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

func TestReleaseStagingSpaceNamesEveryShortHost(t *testing.T) {
	answers := map[string]string{
		"core-1": "/tmp 20971520 /\n/opt 20971520 /\n",          // 20 GiB on one filesystem
		"core-2": "/tmp 1572864 /\n/opt 1572864 /\n",            // 1.5 GiB shared, 3 GiB needed
		"core-3": "/tmp 524288 /tmp\n/opt 20971520 /\n",         // /tmp alone is short
		"core-4": "/tmp 1048576 /tmp\n/opt 2097152 /opt/data\n", // exactly enough on both
	}
	hosts := []inventory.Host{{Name: "core-1"}, {Name: "core-2"}, {Name: "core-3"}, {Name: "core-4"}, {Name: "core-5"}}
	var out strings.Builder
	err := checkReleaseStagingSpace(context.Background(), &out, hosts, func(_ context.Context, host inventory.Host, _ string) (string, error) {
		if answer, ok := answers[host.Name]; ok {
			return answer, nil
		}
		return "", errors.New("connection refused")
	})
	if err == nil {
		t.Fatal("short hosts were accepted")
	}
	for _, want := range []string{
		"core-2: / has 1.5 GiB free and needs 3.0 GiB for /tmp and /opt, 1.5 GiB short",
		"core-3: /tmp has 0.5 GiB free and needs 1.0 GiB for /tmp, 0.5 GiB short",
		"core-5: free space could not be read: connection refused",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not say %q:\n%v", want, err)
		}
	}
	for _, fine := range []string{"core-1", "core-4"} {
		if strings.Contains(err.Error(), fine) {
			t.Errorf("error names %s, which has room:\n%v", fine, err)
		}
	}
	for _, malformed := range []string{"", "/tmp many /\n/opt 1 /\n", "/tmp 20971520 /\n"} {
		if err := checkReleaseStagingSpace(context.Background(), &out, hosts[:1], func(context.Context, inventory.Host, string) (string, error) {
			return malformed, nil
		}); err == nil {
			t.Errorf("unreadable answer %q was accepted", malformed)
		}
	}
}

func TestReleaseStagingHostsCoverEveryHostTheReleaseWritesTo(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"a": {Name: "a"}, "b": {Name: "b"}, "c": {Name: "c"}, "idle": {Name: "idle"}},
		Services: map[string]inventory.ServiceConfig{
			"bridge": {Enabled: true, Hosts: []string{"b", "a"}},
		},
	}
	hosts := releaseStagingHosts(manifest, []string{"bridge"},
		[]releaseHostConvergenceStep{{Task: &orchestrator.Task{Host: "a"}}, {Label: "Kafka topics"}},
		[]*orchestrator.Task{{Host: "c"}})
	names := make([]string, 0, len(hosts))
	for _, host := range hosts {
		names = append(names, host.Name)
	}
	if got := strings.Join(names, " "); got != "a b c" {
		t.Fatalf("hosts = %q, want a b c", got)
	}
}

// A host without room stops the release, also a dry run, before any step ran.
func TestReleaseApplyRefusesAHostWithoutStagingSpace(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry-run=%t", dryRun), func(t *testing.T) {
			h := &releaseApplyHarness{}
			h.install(t)
			var asked sync.Map
			releaseHostCommandFn = func(_ context.Context, _ *ssh.Pool, host inventory.Host, _ string) (string, error) {
				asked.Store(host.Name, true)
				return "/tmp 1024 /\n/opt 1024 /\n", nil
			}
			migrated := false
			releaseRunMigrateFn = func(*cobra.Command, *resolvedCluster, bool, string, bool, string, bool, bool) error {
				migrated = true
				return nil
			}
			_, err := runReleaseApplyForTest(t, releaseApplyOptions{version: "v0.3.11", dryRun: dryRun, yes: true})
			if err == nil || !strings.Contains(err.Error(), "not enough disk space") {
				t.Fatalf("err = %v, want the disk space refusal", err)
			}
			if h.mutationCalled || migrated {
				t.Fatal("the release changed the cluster before refusing")
			}
			count := 0
			asked.Range(func(any, any) bool { count++; return true })
			if count == 0 {
				t.Fatal("no host was asked")
			}
		})
	}
}
