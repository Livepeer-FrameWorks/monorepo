package cmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

func stubLocalDisk(t *testing.T, free func(dir string) (uint64, uint64, error)) {
	t.Helper()
	dirs, probe := localStagingDirs, localFreeSpaceFn
	t.Cleanup(func() { localStagingDirs, localFreeSpaceFn = dirs, probe })
	localStagingDirs = func() ([]localStagingDir, error) {
		return []localStagingDir{{"/tmp", 256 * mebibyte}, {"/cache", 128 * mebibyte}, {"/ansible", 128 * mebibyte}}, nil
	}
	localFreeSpaceFn = free
}

func TestLocalSpaceAddsUpDirectoriesOnOneFilesystem(t *testing.T) {
	stubLocalDisk(t, func(dir string) (uint64, uint64, error) {
		if dir == "/tmp" {
			return 256 * mebibyte, 1, nil
		}
		return 200 * mebibyte, 2, nil
	})
	err := checkLocalSpace(io.Discard)
	if err == nil || !strings.Contains(err.Error(), "200 MiB free, 256 MiB needed for /cache and /ansible, 56 MiB short") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "/tmp") {
		t.Fatalf("the filesystem with room is named: %v", err)
	}
	localFreeSpaceFn = func(string) (uint64, uint64, error) { return 512 * mebibyte, 1, nil }
	if err := checkLocalSpace(io.Discard); err != nil {
		t.Fatalf("exactly enough room was refused: %v", err)
	}
	localFreeSpaceFn = func(string) (uint64, uint64, error) { return 0, 0, errors.New("unreadable") }
	if err := checkLocalSpace(io.Discard); err == nil {
		t.Fatal("an unreadable filesystem was accepted")
	}
}

func TestLocalFreeSpaceJudgesAMissingDirectoryByItsParent(t *testing.T) {
	root := t.TempDir()
	_, want, err := localFreeSpaceFn(root)
	if err != nil {
		t.Fatal(err)
	}
	free, got, err := localFreeSpaceFn(filepath.Join(root, "not", "there"))
	if err != nil || got != want || free == 0 {
		t.Fatalf("free = %d on %d, %v; want the filesystem %d of the parent", free, got, err, want)
	}
}

// A full disk on the operator's machine stops the release, also a dry run,
// before any host is asked.
func TestReleaseApplyRefusesAMachineWithoutSpace(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		h := &releaseApplyHarness{}
		h.install(t)
		stubLocalDisk(t, func(string) (uint64, uint64, error) { return mebibyte, 1, nil })
		releaseHostCommandFn = func(context.Context, *ssh.Pool, inventory.Host, string) (string, error) {
			t.Error("a host was asked")
			return "", nil
		}
		_, err := runReleaseApplyForTest(t, releaseApplyOptions{version: "v0.3.11", dryRun: dryRun, yes: true})
		if err == nil || !strings.Contains(err.Error(), "not enough disk space on this machine") || h.mutationCalled {
			t.Fatalf("dry-run=%t: err = %v, changed = %t", dryRun, err, h.mutationCalled)
		}
	}
}

// Every command that provisions hosts from this machine stops on a full disk
// before it contacts one, also when it only plans.
func TestProvisioningRefusesAMachineWithoutSpace(t *testing.T) {
	previous := fwcfg.GetRuntimeOverrides()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{ConfigPath: filepath.Join(t.TempDir(), "missing.yaml")})
	t.Cleanup(func() { fwcfg.SetRuntimeOverrides(previous) })
	stubLocalDisk(t, func(string) (uint64, uint64, error) { return mebibyte, 1, nil })
	missing := filepath.Join(t.TempDir(), "edges.yaml")
	for name, run := range map[string]func() error{
		"cluster provision": func() error {
			cmd := newClusterProvisionCmd()
			cmd.SetContext(t.Context())
			cmd.SetOut(io.Discard)
			rc := &resolvedCluster{Manifest: &inventory.Manifest{}, ManifestPath: missing}
			return runProvision(cmd, rc, "all", "v0.3.11", true, false, false, false)
		},
		"edge provision": func() error { return runCommandForTest(t, newEdgeProvisionCmd(), "--ssh", "edge.invalid", "--dry-run") },
		"cluster upgrade": func() error {
			return runCommandForTest(t, newClusterUpgradeCmd(), "bridge", "--manifest", missing, "--dry-run")
		},
		"edge provision --manifest": func() error { return runCommandForTest(t, newEdgeProvisionCmd(), "--manifest", missing) },
		"edge deploy": func() error {
			return runCommandForTest(t, newEdgeDeployCmd(), "--enrollment-token", "t", "--foghorn-addr", "127.0.0.1:1", "--ssh", "edge.invalid")
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "not enough disk space on this machine") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func runCommandForTest(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(t.Context())
}
