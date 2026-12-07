package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/gitops"
)

// The command prints the role's artifact variables from the newest catalog
// release, skips any variable the caller already set, and fetches nothing for
// a role without artifacts.
func TestMoleculeArtifactsKeepsExplicitVariables(t *testing.T) {
	catalog := releases.Catalog()
	version := catalog[len(catalog)-1].Version + "-rc1"
	fetches := 0
	fetch := func(channel, v string) (*gitops.Manifest, error) {
		fetches++
		if channel != "candidate" || v != "latest" {
			return nil, errors.New("not published")
		}
		return &gitops.Manifest{PlatformVersion: version, NativeBinaries: []gitops.NativeBinary{{
			Name:      "privateer",
			Artifacts: []gitops.Artifact{{Arch: "linux-amd64", URL: "https://example.test/privateer.tar.gz", Checksum: "sha256:aa"}},
		}}}, nil
	}
	env := map[string]string{}
	lookup := func(name string) (string, bool) { v, ok := env[name]; return v, ok }

	var out, status bytes.Buffer
	if err := runMoleculeArtifacts(t.Context(), &out, &status, "privateer", "amd64", fetch, lookup); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "PRIVATEER_ARTIFACT_URL=https://example.test/privateer.tar.gz\nPRIVATEER_ARTIFACT_CHECKSUM=sha256:aa\n" {
		t.Fatalf("output = %q", got)
	}
	if !strings.Contains(status.String(), version) {
		t.Errorf("status %q does not name release %s", status.String(), version)
	}

	env["PRIVATEER_ARTIFACT_URL"] = "file:///tmp/source-built.tar.gz"
	out.Reset()
	if err := runMoleculeArtifacts(t.Context(), &out, &status, "privateer", "amd64", fetch, lookup); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "PRIVATEER_ARTIFACT_CHECKSUM=sha256:aa\n" {
		t.Fatalf("an explicitly set variable was overridden: %q", got)
	}

	fetches = 0
	out.Reset()
	if err := runMoleculeArtifacts(t.Context(), &out, &status, "postgres", "amd64", fetch, lookup); err != nil || out.Len() != 0 || fetches != 0 {
		t.Fatalf("role without artifacts: output %q, %d fetches, %v", out.String(), fetches, err)
	}
}
