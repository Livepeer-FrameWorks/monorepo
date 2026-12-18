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

// A transaction that moves the GNU C library to another upstream version is called out, on Arch as on Debian:
// PostgreSQL versions libc collations by that upstream version.
func TestOSUpdateCheckReportsCLibraryUpstreamChange(t *testing.T) {
	arch := "FW_PLATFORM_PACKAGE_MANAGER=pacman\n" +
		"FW_PACKAGE=glibc\t2.43+r5+g856c426a7534-1\t2.44+r95+ga19add984c22-1\n" +
		"FW_PACKAGE=postgresql\t18.3-2\t18.7-1\n" +
		"FW_UPGRADE_SUMMARY=2 package changes (cached Arch system transaction)\nFW_OS_CHECK_COMPLETE=true\n"
	if got := parseOSUpdateCheckOutput(arch, osUpdateCheckResult{}).CLibraryChange; got != "2.43 -> 2.44" {
		t.Fatalf("Arch glibc 2.43 -> 2.44 reported as %q", got)
	}
	cases := map[string]string{
		"libc6\t2.39-0ubuntu8.8\t2.39-0ubuntu8.9":          "",
		"libc6:amd64\t2.36-9+deb12u9\t2.36-9+deb12u10":     "",
		"glibc\t2.44+r2+gaaaa-1\t2.44+r95+ga19add984c22-1": "",
		"libc6\t2.39-0ubuntu8.9\t1:2.41-6ubuntu1":          "2.39 -> 2.41",
		"libc-bin\t2.39-0ubuntu8.9\t2.41-6ubuntu1":         "",
		"libc6\t\t2.41-6ubuntu1":                           "",
	}
	for line, want := range cases {
		out := "FW_PLATFORM_PACKAGE_MANAGER=apt\nFW_PACKAGE=" + line + "\nFW_UPGRADE_SUMMARY=1 upgraded\nFW_OS_CHECK_COMPLETE=true\n"
		if got := parseOSUpdateCheckOutput(out, osUpdateCheckResult{}).CLibraryChange; got != want {
			t.Fatalf("%q: C library change = %q, want %q", line, got, want)
		}
	}
}
