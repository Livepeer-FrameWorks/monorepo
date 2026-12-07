package hostfacts

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func sum(content string) string {
	digest := sha256.Sum256([]byte(content))
	return hex.EncodeToString(digest[:])
}

// fakeHost builds a /proc tree with one MistController (pid 40) and its
// child (pid 41), a controller binary, and an ffmpeg on the controller's PATH.
func fakeHost(t *testing.T, noNewPrivs string) (Sources, string) {
	t.Helper()
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	bin := filepath.Join(root, "opt", "mistserver", "bin")
	controller := filepath.Join(bin, "MistController")
	writeFile(t, controller, "installed-controller", 0o755)
	writeFile(t, filepath.Join(root, "usr", "bin", "ffmpeg"), "ffmpeg", 0o755)

	writeFile(t, filepath.Join(proc, "40", "comm"), "MistController\n", 0o644)
	writeFile(t, filepath.Join(proc, "40", "status"), "Name:\tMistController\nPPid:\t1\nNoNewPrivs:\t"+noNewPrivs+"\nSeccomp:\t2\n", 0o644)
	env := strings.Join([]string{
		"PATH=" + filepath.Join(root, "usr", "bin"),
		"MIST_ALLOWED_COMMANDS=ffmpeg,gst-launch-1.0",
		"MIST_CONFIGURED_READ_PATHS=/srv/demo",
		"MIST_API_PASSWORD=not-a-sandbox-variable",
	}, "\x00") + "\x00"
	writeFile(t, filepath.Join(proc, "40", "environ"), env, 0o644)
	writeFile(t, filepath.Join(proc, "40", "running-exe"), "running-controller", 0o755)
	if err := os.Symlink(filepath.Join(proc, "40", "running-exe"), filepath.Join(proc, "40", "exe")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(proc, "41", "comm"), "MistController\n", 0o644)
	writeFile(t, filepath.Join(proc, "41", "status"), "Name:\tMistController\nPPid:\t40\nNoNewPrivs:\t0\n", 0o644)
	writeFile(t, filepath.Join(proc, "sys", "net", "mptcp", "enabled"), "1\n", 0o644)

	return Sources{
		ProcRoot:        proc,
		ShmPath:         "/dev/shm",
		KernelVersion:   func() string { return "7.3.0-test" },
		LandlockABI:     func() int32 { return 7 },
		ShmSize:         func(string) (uint64, error) { return 1 << 30, nil },
		EdgeDomain:      func() (string, bool) { return "edge-1.example.net", true },
		ControllerPath:  func(string) (string, error) { return controller, nil },
		Now:             func() time.Time { return time.Unix(1_800_000_000, 0) },
		HelmsmanLookExe: func(string) (string, error) { return "", os.ErrNotExist },
	}, root
}

// The facts operators checked over SSH come from the kernel and from the
// running MistServer controller's /proc entries; only the sandbox variables
// of its environment are reported.
func TestCollectReadsHostAndMistControllerFacts(t *testing.T) {
	sources, root := fakeHost(t, "1")
	facts := Collect(sources)
	if facts.GetKernelVersion() != "7.3.0-test" || facts.GetLandlockAbi() != 7 || facts.GetShmSizeBytes() != 1<<30 {
		t.Fatalf("kernel facts = %v", facts)
	}
	if facts.MptcpEnabled == nil || !facts.GetMptcpEnabled() {
		t.Fatalf("mptcp = %v, want enabled", facts.MptcpEnabled)
	}
	if facts.MistNoNewPrivileges == nil || !facts.GetMistNoNewPrivileges() {
		t.Fatalf("controller no-new-privileges = %v, want true from the parent controller", facts.MistNoNewPrivileges)
	}
	if !facts.GetMistEnvironmentRead() {
		t.Fatal("controller environment not read")
	}
	want := map[string]string{"MIST_ALLOWED_COMMANDS": "ffmpeg,gst-launch-1.0", "MIST_CONFIGURED_READ_PATHS": "/srv/demo"}
	if got := facts.GetMistSandboxEnv(); len(got) != len(want) || got["MIST_ALLOWED_COMMANDS"] != want["MIST_ALLOWED_COMMANDS"] || got["MIST_CONFIGURED_READ_PATHS"] != want["MIST_CONFIGURED_READ_PATHS"] {
		t.Fatalf("sandbox env = %v, want %v and nothing else", got, want)
	}
	if facts.GetFfmpegPath() != filepath.Join(root, "usr", "bin", "ffmpeg") {
		t.Fatalf("ffmpeg = %q, want the one on the controller's PATH", facts.GetFfmpegPath())
	}
	if facts.GetMistInstalledControllerSha256() != sum("installed-controller") || facts.GetMistRunningControllerSha256() != sum("running-controller") {
		t.Fatalf("controller digests = %s / %s", facts.GetMistInstalledControllerSha256(), facts.GetMistRunningControllerSha256())
	}
	if facts.HasEdgeDomain == nil || !facts.GetHasEdgeDomain() || facts.GetCollectedAtUnix() != 1_800_000_000 {
		t.Fatalf("edge domain / time = %v / %d", facts.HasEdgeDomain, facts.GetCollectedAtUnix())
	}
}

// Without a controller nothing about it is claimed; without MPTCP or a seed
// those facts stay unset rather than false.
func TestCollectLeavesUnknownFactsUnset(t *testing.T) {
	sources, _ := fakeHost(t, "0")
	sources.ProcRoot = t.TempDir()
	sources.EdgeDomain = func() (string, bool) { return "", false }
	sources.LandlockABI = func() int32 { return 0 }
	facts := Collect(sources)
	if facts.MistNoNewPrivileges != nil || facts.GetMistEnvironmentRead() || facts.GetMistRunningControllerSha256() != "" {
		t.Fatalf("controller facts without a controller: %v", facts)
	}
	if facts.MptcpEnabled != nil || facts.HasEdgeDomain != nil || facts.GetLandlockAbi() != 0 {
		t.Fatalf("unknown facts reported: %v", facts)
	}
}
