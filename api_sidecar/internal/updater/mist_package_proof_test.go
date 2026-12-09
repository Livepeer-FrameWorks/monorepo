package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// writeMistPackage writes files under root and, unless noList, the package's
// share/mistserver/SHA256SUMS in the format MistServer's
// scripts/package-manifest.sh writes: sorted by path, two spaces, no entry
// for the list itself.
func writeMistPackage(t *testing.T, root string, files map[string]string, noList bool) {
	t.Helper()
	paths := make([]string, 0, len(files))
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), []byte(`{"component":"mistserver","version":"v3.10.2"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if noList {
		return
	}
	sort.Strings(paths)
	var list strings.Builder
	for _, path := range paths {
		sum := sha256.Sum256([]byte(files[path]))
		list.WriteString(hex.EncodeToString(sum[:]) + "  " + path + "\n")
	}
	writeMistList(t, root, list.String())
}

func writeMistList(t *testing.T, root, list string) {
	t.Helper()
	path := filepath.Join(root, "share", "mistserver", "SHA256SUMS")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
}

var mistPackageFiles = map[string]string{
	"bin/MistController": "controller",
	"bin/MistInHLS":      "hls input",
	"lib/libmist.so":     "library",
	"share/mistserver/x": "data",
}

// Every listed file is read and hashed; anything else in the install root
// (Helmsman's markers, manifest.json, files of other installs) is not part of
// the proof.
func TestMistPackageProofVerifiesEveryListedFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, mistPackageFiles, false)
	if err := os.WriteFile(filepath.Join(root, ".installed-abc"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	listed, err := os.ReadFile(filepath.Join(root, "share", "mistserver", "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	listSum := sha256.Sum256(listed)

	proof := checkMistPackage(root)
	if proof.GetState() != "verified" || proof.GetFilesChecked() != 4 || proof.GetFilesFailed() != 0 || len(proof.GetFailures()) != 0 {
		t.Fatalf("proof %+v, want verified with 4 files", proof)
	}
	if proof.GetVersion() != "v3.10.2" || proof.GetListSha256() != hex.EncodeToString(listSum[:]) || proof.GetCheckedAtUnix() == 0 {
		t.Errorf("proof %+v, want the manifest version, the list's hash and the check time", proof)
	}
}

// A link is listed with the hash of the file it points to.
func TestMistPackageProofHashesALinkByItsTarget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, map[string]string{"lib/libmist.so.1": "library"}, true)
	if err := os.Symlink("libmist.so.1", filepath.Join(root, "lib", "libmist.so")); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("library"))
	hash := hex.EncodeToString(sum[:])
	writeMistList(t, root, hash+"  lib/libmist.so\n"+hash+"  lib/libmist.so.1\n")
	if proof := checkMistPackage(root); proof.GetState() != "verified" || proof.GetFilesChecked() != 2 {
		t.Fatalf("proof %+v, want both entries verified", proof)
	}
}

func TestMistPackageProofReportsMissingAndChangedFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, mistPackageFiles, false)
	if err := os.WriteFile(filepath.Join(root, "bin", "MistInHLS"), []byte("replaced"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "lib", "libmist.so")); err != nil {
		t.Fatal(err)
	}
	proof := checkMistPackage(root)
	if proof.GetState() != "mismatch" || proof.GetFilesChecked() != 4 || proof.GetFilesFailed() != 2 {
		t.Fatalf("proof %+v, want a mismatch of 2 of 4 files", proof)
	}
	failures := strings.Join(proof.GetFailures(), "; ")
	if !strings.Contains(failures, "bin/MistInHLS: ") || !strings.Contains(failures, "lib/libmist.so: ") {
		t.Errorf("failures %q, want both files named", failures)
	}
}

func TestMistPackageProofNamesAtMostTenFailures(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	var list strings.Builder
	for i := range 25 {
		list.WriteString(strings.Repeat("0", 64) + "  bin/Mist" + string(rune('A'+i)) + "\n")
	}
	writeMistList(t, root, list.String())
	proof := checkMistPackage(root)
	if proof.GetState() != "mismatch" || proof.GetFilesFailed() != 25 || len(proof.GetFailures()) != 10 {
		t.Fatalf("proof state %q, %d failed, %d named; want a mismatch of 25 with 10 named", proof.GetState(), proof.GetFilesFailed(), len(proof.GetFailures()))
	}
}

// A package from before the list existed proves nothing either way.
func TestMistPackageProofWithoutAListIsNoList(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, mistPackageFiles, true)
	if proof := checkMistPackage(root); proof.GetState() != "no_list" || proof.GetVersion() != "v3.10.2" {
		t.Fatalf("proof %+v, want no_list with the manifest version", proof)
	}
	if proof := checkMistPackage(filepath.Join(t.TempDir(), "absent")); proof.GetState() != "no_list" {
		t.Fatalf("proof %+v for a missing install, want no_list", proof)
	}
}

// A list that cannot be followed is never a pass: malformed lines, paths
// outside the install root and an empty list are unreadable.
func TestMistPackageProofRefusesAMalformedList(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for name, list := range map[string]string{
		"one space":         hash + " bin/MistController\n",
		"upper-case hash":   strings.ToUpper(hash) + "  bin/MistController\n",
		"short hash":        hash[:60] + "  bin/MistController\n",
		"absolute path":     hash + "  /etc/passwd\n",
		"path leaves root":  hash + "  ../outside\n",
		"empty path":        hash + "  \n",
		"blank line inside": hash + "  bin/A\n\n" + hash + "  bin/B\n",
		"empty list":        "",
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "mistserver")
			writeMistList(t, root, list)
			if proof := checkMistPackage(root); proof.GetState() != "unreadable" || len(proof.GetFailures()) == 0 {
				t.Fatalf("proof %+v, want unreadable with its reason", proof)
			}
		})
	}
}

// After every check the newest proof is what Helmsman reports; the request it
// answers is named in it.
func TestProveInstalledMistKeepsTheNewestProof(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, mistPackageFiles, false)
	t.Cleanup(setMistInstallForTest(root, func(string) bool { return false }))
	t.Cleanup(resetMistPackageProofForTest())

	if got := LatestMistPackageProof(); got != nil {
		t.Fatalf("proof before any check %+v, want none", got)
	}
	first := ProveInstalledMist(t.Context(), "attempt-1")
	if first.GetState() != "verified" || first.GetRequestId() != "attempt-1" {
		t.Fatalf("proof %+v, want verified for attempt-1", first)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "MistController"), []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	second := ProveInstalledMist(t.Context(), "request-2")
	latest := LatestMistPackageProof()
	if second.GetState() != "mismatch" || latest.GetState() != "mismatch" || latest.GetRequestId() != "request-2" {
		t.Fatalf("second proof %+v, latest %+v; want the mismatch of request-2", second, latest)
	}
	latest.State = "edited"
	if LatestMistPackageProof().GetState() != "mismatch" {
		t.Error("a caller's copy changed the kept proof")
	}
}

// A check waits for an install that holds the install directory's lock, so it
// never reads a package half replaced, and a check whose request ends first
// reports that it could not read the package.
func TestProveInstalledMistWaitsForTheInstallLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mistserver")
	writeMistPackage(t, root, mistPackageFiles, false)
	t.Cleanup(setMistInstallForTest(root, func(string) bool { return false }))
	t.Cleanup(resetMistPackageProofForTest())
	unlock, err := lockInstallDir(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *ipcpb.MistPackageProof, 1)
	go func() { done <- ProveInstalledMist(t.Context(), "attempt-1") }()
	select {
	case proof := <-done:
		unlock()
		t.Fatalf("checked %+v while another installer held the lock", proof)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case proof := <-done:
		if proof.GetState() != "verified" {
			t.Fatalf("proof %+v after the install, want verified", proof)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the check did not run after the lock was released")
	}

	unlock, err = lockInstallDir(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if proof := ProveInstalledMist(ctx, "attempt-2"); proof.GetState() != "unreadable" || proof.GetRequestId() != "attempt-2" {
		t.Fatalf("proof %+v of a check that ended while waiting, want unreadable", proof)
	}
}
