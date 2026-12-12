package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOSUpdateChecksArchWithCachedIndexes(t *testing.T) {
	script := osUpdateCheckScript(osUpdateCheckOptions{packages: []string{"chrony"}})
	if !strings.Contains(script, "pacman -Sup") {
		t.Fatal("OS inspection must simulate a coherent Arch transaction using its cached indexes")
	}
}

func TestOSUpdateReportsArchDependencyConflictAndFullTransaction(t *testing.T) {
	dir := t.TempDir()
	fixture := `#!/bin/sh
case "$1" in
  -Sp) printf '%s\n' 'upgrading nettle breaks dependency required by wget' >&2; exit 1 ;;
  -Sup) printf '%s\n' ':: Starting full system upgrade...' 'nettle 4.0' 'chrony 4.9' ;;
  -Q) printf '%s\n' 'nettle 3.10.2' 'wget 1.25' ;;
  *) exit 99 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "pacman"), []byte(fixture), 0o700); err != nil {
		t.Fatal(err)
	}
	script := `fw_manager=pacman
echo FW_PLATFORM_DISTRIBUTION=arch
echo FW_PLATFORM_PACKAGE_MANAGER=pacman
set -- chrony
` + osPackageTransactionProbe
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	stdout, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("simulate Arch transactions: %v\n%s", err, stdout)
	}
	result := parseOSUpdateCheckOutput(string(stdout), osUpdateCheckResult{RebootStatus: "unknown"})
	if result.Error != "" || !result.Pending || result.RebootStatus != "unknown" || result.RebootRequired || result.Platform.Distribution != "arch" {
		t.Fatalf("unexpected check result: %+v", result)
	}
	if result.RequestError == "" || len(result.Packages) != 2 || result.Packages[1] != (osPackageChange{Name: "chrony", Candidate: "4.9"}) {
		t.Fatalf("missing the package conflict or transaction: %+v", result)
	}
}

func TestOSUpdateUnfinishedCheckIsNotClean(t *testing.T) {
	result := parseOSUpdateCheckOutput("FW_PLATFORM_PACKAGE_MANAGER=apt\n", osUpdateCheckResult{})
	if result.Error == "" {
		t.Fatal("an incomplete package probe must report an error")
	}
}
