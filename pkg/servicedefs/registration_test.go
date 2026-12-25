package servicedefs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestIsPlatformService(t *testing.T) {
	for _, id := range []string{"commodore", "privateer", "chartroom"} {
		if !IsPlatformService(id) {
			t.Errorf("%s is a platform service", id)
		}
	}
	for _, id := range []string{"", "Commodore", "postgres", "livepeer-gateway", "edge-egress", "unknown"} {
		if IsPlatformService(id) {
			t.Errorf("%s is not a platform service", id)
		}
	}
}

// Every service whose main program builds a registration, and no other, is
// marked as registering itself.
func TestRegistersItselfMatchesTheServices(t *testing.T) {
	registration := regexp.MustCompile(`qmbootstrap\.ServiceRegistration\{\s*ServiceType:\s*"([a-z-]+)"`)
	var found []string
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		top, _, _ := strings.Cut(rel, string(filepath.Separator))
		if entry.IsDir() {
			if rel != "." && !strings.HasPrefix(top, "api_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, match := range registration.FindAllStringSubmatch(string(source), -1) {
			found = append(found, match[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	want := make([]string, 0, len(selfRegistering))
	for id := range selfRegistering {
		want = append(want, id)
	}
	slices.Sort(want)
	if !slices.Equal(slices.Compact(found), want) {
		t.Fatalf("services that register themselves: %v, marked: %v", found, want)
	}
}
