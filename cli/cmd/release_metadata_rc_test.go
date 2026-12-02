package cmd

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"frameworks/cli/internal/releases"

	fwv "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
)

// An rc tag builds a CLI that reports the rc version. The pending release's
// floor must let that CLI deploy its own release.
func TestReleaseMetadataLetsTheRCCLIDeployItsRelease(t *testing.T) {
	cmd := newReleaseMetadataCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"v0.3.13-rc1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("release-metadata v0.3.13-rc1: %v", err)
	}
	if !strings.Contains(buf.String(), "min_cli_version: ") {
		t.Fatalf("metadata carries no min_cli_version:\n%s", buf.String())
	}
}

// The v0.3.17 floor is the first CLI that embeds the release's migrations and rollback checks.
func TestReleaseMetadataV0317CLIFloor(t *testing.T) {
	metadata := func(version string) (string, error) {
		cmd := newReleaseMetadataCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{version})
		err := cmd.Execute()
		return out.String(), err
	}
	if out, err := metadata("v0.3.17-beta.1"); err == nil {
		t.Errorf("v0.3.17-beta.1 is below the CLI floor but got metadata:\n%s", out)
	}
	for _, version := range []string{"v0.3.17-rc1", "v0.3.17-rc2", "v0.3.17"} {
		out, err := metadata(version)
		if err != nil || !strings.Contains(out, "min_cli_version: v0.3.17-rc1\n") {
			t.Errorf("metadata of %s: err=%v\n%s", version, err, out)
		}
	}

	previous := fwv.Version
	t.Cleanup(func() { fwv.Version = previous })
	for _, tt := range []struct {
		cli    string
		unsafe bool
		ok     bool
	}{
		{"v0.3.16", false, false},
		{"v0.3.17-beta.1", false, false},
		// A build past a tag counts as that tag.
		{"v0.3.17-beta.1-30-gabcdef1-dirty", false, false},
		{"v0.3.17-rc1-1-gabcdef1-dirty", false, true},
		{"v0.3.17-rc1", false, true},
		{"v0.3.17", false, true},
		{"dev", false, false},
		{"dev", true, true},
	} {
		fwv.Version = tt.cli
		if err := checkCLIVersionFloor(io.Discard, releases.MinCLIVersionFor("v0.3.17"), tt.unsafe); (err == nil) != tt.ok {
			t.Errorf("CLI %s (unsafe=%t): err = %v, want ok=%t", tt.cli, tt.unsafe, err, tt.ok)
		}
	}
}

func TestCheckReleaseDeploysItself(t *testing.T) {
	cases := []struct {
		version, minCLI string
		ok              bool
	}{
		{"v0.3.13-rc1", "v0.3.13", false},
		{"v0.3.13-rc2", "v0.3.13-rc3", false},
		{"v0.3.13-rc1", "v0.3.13-rc1", true},
		{"v0.3.13-rc2", "v0.3.13-rc1", true},
		{"v0.3.13", "v0.3.13-rc1", true},
		{"v0.3.13", "v0.3.13", true},
		{"v0.3.13", "", true},
	}
	for _, tc := range cases {
		err := checkReleaseDeploysItself(tc.version, tc.minCLI)
		if (err == nil) != tc.ok {
			t.Errorf("checkReleaseDeploysItself(%s, %s) = %v, want ok=%v", tc.version, tc.minCLI, err, tc.ok)
		}
	}
}
