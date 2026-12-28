package updater

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func goldenMist() *ipcpb.DesiredComponent {
	return &ipcpb.DesiredComponent{
		Component:        "mist",
		Version:          "v3.10.2",
		ArtifactUrl:      "https://example.test/mistserver-linux-amd64-v3.10.2.tar.gz?a=1&b=2",
		Checksum:         "sha256:" + strings.Repeat("a", 64),
		DebugArtifactUrl: "https://example.test/mistserver-linux-amd64-debug-v3.10.2.tar.gz",
		DebugChecksum:    "sha256:" + strings.Repeat("d", 64),
	}
}

// installedMist is an install whose manifest names another directory and lacks
// the debug symbols.
func installedMist(t *testing.T, component *ipcpb.DesiredComponent) (root, want string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "mistserver")
	t.Cleanup(setMistInstallForTest(root, func(string) bool { return true }))
	t.Cleanup(SetServiceControllerForTest(&stepRecordingController{}))
	writeProgram(t, filepath.Join(root, "bin", "MistController"), "controller")
	if err := writeComponentInstallSentinel(root, component); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), []byte(`{"install_dir": "/opt/.mistserver-root-1", "version": "v3.10.1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile(filepath.Join("testdata", "mist-manifest.golden"))
	if err != nil {
		t.Fatal(err)
	}
	return root, strings.ReplaceAll(string(golden), "/opt/frameworks/mistserver", root)
}

func readRecord(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
}

func TestInstalledMistGetsTheManifestTheRoleWrites(t *testing.T) {
	root, want := installedMist(t, goldenMist())
	manifest := filepath.Join(root, "manifest.json")

	other := goldenMist()
	other.Checksum = "sha256:" + strings.Repeat("b", 64)
	if written, err := CompleteInstallRecord(t.Context(), other); written || err != nil || readRecord(t, manifest) == want {
		t.Fatalf("a package that is not installed: written = %t, %v", written, err)
	}
	if written, err := CompleteInstallRecord(t.Context(), goldenMist()); !written || err != nil {
		t.Fatalf("written = %t, %v", written, err)
	}
	if got := readRecord(t, manifest); got != want {
		t.Fatalf("manifest:\n%s\nthe role writes:\n%s", got, want)
	}
	if written, err := CompleteInstallRecord(t.Context(), goldenMist()); written || err != nil {
		t.Fatalf("a correct manifest: written = %t, %v", written, err)
	}
}

// An update for the package that runs already changes no file of it, but its
// manifest names the new release.
func TestUpdateToTheRunningMistRecordsItsManifest(t *testing.T) {
	root, want := installedMist(t, goldenMist())
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	t.Setenv("HOME", t.TempDir())
	if result := Apply(t.Context(), goldenMist()); !result.Success {
		t.Fatalf("result = %+v", result)
	}
	if got := readRecord(t, filepath.Join(root, "manifest.json")); got != want {
		t.Fatalf("manifest:\n%s\nthe role writes:\n%s", got, want)
	}
}

func TestInstalledHelmsmanGetsItsReceipt(t *testing.T) {
	component := &ipcpb.DesiredComponent{Component: "helmsman", Version: "v2", Checksum: "sha256:new"}
	for name, tc := range map[string]struct {
		receipt string
		marker  string
		change  bool
		want    string
	}{
		"no receipt":                    {marker: "sha256:new", want: "new"},
		"receipt of the program before": {receipt: "old", marker: "sha256:new", want: "new"},
		"another package installed":     {receipt: "old", marker: "sha256:other", want: "old"},
		"changed after its install":     {receipt: "old", marker: "sha256:new", change: true, want: "old"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			exe, receipt := filepath.Join(dir, "helmsman"), filepath.Join(dir, ".binary-sha256")
			t.Cleanup(SetHelmsmanExecutableForTest(exe))
			writeProgram(t, exe, "new")
			if tc.receipt != "" {
				if err := os.WriteFile(receipt, []byte(sha256Hex([]byte(tc.receipt))+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeComponentInstallSentinel(dir, &ipcpb.DesiredComponent{Checksum: tc.marker}); err != nil {
				t.Fatal(err)
			}
			if tc.change {
				// More than one tick of the clock that stamps files.
				time.Sleep(50 * time.Millisecond)
				writeProgram(t, exe, "changed")
				if err := os.Chtimes(exe, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
					t.Fatal(err)
				}
			}
			written, err := CompleteInstallRecord(t.Context(), component)
			if err != nil || written != (tc.want == "new") {
				t.Fatalf("written = %t, %v", written, err)
			}
			if got := readRecord(t, receipt); got != sha256Hex([]byte(tc.want))+"\n" {
				t.Fatalf("receipt = %q, want the one of %q", got, tc.want)
			}
		})
	}
}
