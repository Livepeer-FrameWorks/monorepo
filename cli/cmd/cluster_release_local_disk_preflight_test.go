package cmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

func stubLocalDisk(t *testing.T, free func(dir string) (uint64, uint64, error)) {
	t.Helper()
	dirs, probe := releaseLocalStagingDirs, localFreeSpaceFn
	t.Cleanup(func() { releaseLocalStagingDirs, localFreeSpaceFn = dirs, probe })
	releaseLocalStagingDirs = func() ([]localStagingDir, error) {
		return []localStagingDir{{"/tmp", 256 * mebibyte}, {"/cache", 128 * mebibyte}, {"/ansible", 128 * mebibyte}}, nil
	}
	localFreeSpaceFn = free
}

func TestReleaseLocalSpaceAddsUpDirectoriesOnOneFilesystem(t *testing.T) {
	stubLocalDisk(t, func(dir string) (uint64, uint64, error) {
		if dir == "/tmp" {
			return 256 * mebibyte, 1, nil
		}
		return 200 * mebibyte, 2, nil
	})
	err := checkReleaseLocalSpace(io.Discard)
	if err == nil || !strings.Contains(err.Error(), "200 MiB free, 256 MiB needed for /cache and /ansible, 56 MiB short") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "/tmp") {
		t.Fatalf("the filesystem with room is named: %v", err)
	}
	localFreeSpaceFn = func(string) (uint64, uint64, error) { return 512 * mebibyte, 1, nil }
	if err := checkReleaseLocalSpace(io.Discard); err != nil {
		t.Fatalf("exactly enough room was refused: %v", err)
	}
	localFreeSpaceFn = func(string) (uint64, uint64, error) { return 0, 0, errors.New("unreadable") }
	if err := checkReleaseLocalSpace(io.Discard); err == nil {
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
