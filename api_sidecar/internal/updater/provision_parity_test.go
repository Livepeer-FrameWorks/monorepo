package updater

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// testdata/mist-manifest.golden is also what the Ansible mistserver role must
// write for the same package (cli/pkg/provisioner), so `edge provision` finds
// nothing to change after an update.
func TestMistUpdateLeavesTheManifestTheRoleWrites(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	t.Cleanup(setMistInstallForTest(root, func(string) bool { return false }))
	t.Cleanup(SetServiceControllerForTest(&stepRecordingController{}))
	previous := verifyMistReload
	verifyMistReload = func(context.Context, string) error { return nil }
	t.Cleanup(func() { verifyMistReload = previous })

	artifact := filepath.Join(t.TempDir(), "mist.zip")
	writeZip(t, artifact, map[string]string{"bin/MistController": "controller"})
	_, err := applyMistServer(t.Context(), artifact, &ipcpb.DesiredComponent{
		Component:        "mist",
		Version:          "v3.10.2",
		ArtifactUrl:      "https://example.test/mistserver-linux-amd64-v3.10.2.tar.gz?a=1&b=2",
		Checksum:         "sha256:" + strings.Repeat("a", 64),
		DebugArtifactUrl: "https://example.test/mistserver-linux-amd64-debug-v3.10.2.tar.gz",
		DebugChecksum:    "sha256:" + strings.Repeat("d", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "mist-manifest.golden"))
	if err != nil {
		t.Fatal(err)
	}
	wantHere := strings.ReplaceAll(string(want), "/opt/frameworks/mistserver", root)
	if string(got) != wantHere {
		t.Fatalf("manifest after an update:\n%s\nthe role writes:\n%s", got, wantHere)
	}
}

// The role reinstalls Helmsman when the program does not match .binary-sha256.
func TestHelmsmanUpdateLeavesTheReceiptTheRoleCompares(t *testing.T) {
	dir, artifact := t.TempDir(), filepath.Join(t.TempDir(), "artifact")
	writeProgram(t, artifact, "new")
	writeProgram(t, filepath.Join(dir, "helmsman"), "old")
	if err := os.WriteFile(filepath.Join(dir, ".binary-sha256"), []byte(sha256Hex([]byte("old"))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetHelmsmanExecutableForTest(filepath.Join(dir, "helmsman")))
	if _, err := applyHelmsman(t.Context(), artifact, &ipcpb.DesiredComponent{Component: "helmsman", Version: "v2", Checksum: "sha256:new"}); err != nil {
		t.Fatal(err)
	}
	receipt, err := os.ReadFile(filepath.Join(dir, ".binary-sha256"))
	if err != nil || string(receipt) != sha256Hex([]byte("new"))+"\n" {
		t.Fatalf("receipt %q (%v), want the sha256 of the installed program", receipt, err)
	}
}
