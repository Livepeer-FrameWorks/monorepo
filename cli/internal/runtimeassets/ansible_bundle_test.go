package runtimeassets

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const holdBundleEnv = "RUNTIMEASSETS_TEST_HOLD_CACHE"

// TestHoldBundle is another CLI process: it resolves its bundle and keeps
// running until its input closes.
func TestHoldBundle(t *testing.T) {
	cache := os.Getenv(holdBundleEnv)
	if cache == "" {
		t.Skip("helper process")
	}
	r := bundleResolver(t, cache, "v1.0.0")
	if _, err := r.ansibleRoot(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdin.Read(make([]byte, 1))
}

func bundleResolver(t *testing.T, cache, version string) *resolver {
	t.Helper()
	r := testResolver(t, miniAnsible(), nil, version, t.TempDir())
	r.cacheRoot = func() (string, error) { return cache, nil }
	r.otherCLIRuns = func() bool { return false }
	return r
}

func bundleNames(t *testing.T, cache string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(cache, "frameworks", "ansible-bundle"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func mustRoot(t *testing.T, r *resolver) string {
	t.Helper()
	root, err := r.ansibleRoot()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestUnpackingABundleRemovesTheUnusedOnes(t *testing.T) {
	cache := t.TempDir()
	holder := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHoldBundle$")
	holder.Env = append(os.Environ(), holdBundleEnv+"="+cache)
	in, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if startErr := holder.Start(); startErr != nil {
		t.Fatal(startErr)
	}
	if _, readErr := out.Read(make([]byte, 6)); readErr != nil {
		t.Fatal(readErr)
	}
	held := bundleNames(t, cache)

	second := mustRoot(t, bundleResolver(t, cache, "v1.1.0"))
	if names := bundleNames(t, cache); len(held) != 1 || len(names) != 2 || names[0] != held[0] {
		t.Fatalf("bundles = %v, want the one of the running CLI %v and the new one", names, held)
	}
	_ = in.Close()
	if waitErr := holder.Wait(); waitErr != nil {
		t.Fatal(waitErr)
	}

	third := bundleResolver(t, cache, "v1.2.0")
	root := mustRoot(t, third)
	// The second resolver lives in this process and still holds its bundle.
	names := bundleNames(t, cache)
	if len(names) != 2 || names[0] != filepath.Base(second) || names[1] != filepath.Base(root) {
		t.Fatalf("bundles = %v, want only %s and %s", names, filepath.Base(second), filepath.Base(root))
	}
}

// A CLI that takes no lock leaves no trace of its use, so its bundle stays
// while any other CLI runs.
func TestABundleWithoutALockGoesOnlyWhenNoOtherCLIRuns(t *testing.T) {
	for _, running := range []bool{true, false} {
		cache := t.TempDir()
		parent := filepath.Join(cache, "frameworks", "ansible-bundle")
		for _, name := range []string{"v0.9.0-0123456789abcdef", ".extract-12345"} {
			if err := os.MkdirAll(filepath.Join(parent, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		r := bundleResolver(t, cache, "v1.0.0")
		r.otherCLIRuns = func() bool { return running }
		root := mustRoot(t, r)
		want := 1
		if running {
			want = 3
		}
		if names := bundleNames(t, cache); len(names) != want || names[len(names)-1] != filepath.Base(root) {
			t.Fatalf("another CLI running = %t: bundles = %v", running, names)
		}
	}
}

// A bundle that another CLI removed is unpacked again.
func TestARemovedBundleIsUnpackedAgain(t *testing.T) {
	r := bundleResolver(t, t.TempDir(), "v1.0.0")
	root := mustRoot(t, r)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if again := mustRoot(t, r); again != root {
		t.Fatalf("root = %q, want %q", again, root)
	}
	if _, err := os.Stat(filepath.Join(root, "ansible.cfg")); err != nil {
		t.Fatal(err)
	}
}

func TestListsOtherCLI(t *testing.T) {
	for list, want := range map[string]bool{
		"  7 /usr/local/bin/frameworks\n":          false,
		"  7 frameworks\n  8 bash\n":               false,
		"  7 frameworks\n  8 frameworks\n":         true,
		"  8 /home/op/frameworks-v0.3.25\n":        true,
		"  8 /src/bin/cli\n":                       true,
		"  8 /opt/frameworks/helmsman/helmsman\n":  false,
		"  8 fw-renamed-by-o\n":                    true,
		"  8 clippy\n  9 /Applications/My App/x\n": false,
	} {
		if got := listsOtherCLI(list, 7, "fw-renamed-by-operator"); got != want {
			t.Errorf("%q = %t, want %t", list, got, want)
		}
	}
}
