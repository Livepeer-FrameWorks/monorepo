package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Khan/genqlient/generate"
)

// TestGenerationIgnoresOperationOrder runs genqlient on the SDK's operations
// in file order and in reverse file order. genqlient reads the operation files
// in map order and builds each input type from the first operation that uses
// it, so any option an operation sets for an input type has to be the same in
// every operation, or the Go type depends on that order. One file in document
// order fixes the order genqlient sees.
func TestGenerationIgnoresOperationOrder(t *testing.T) {
	configPath, err := filepath.Abs("../../genqlient.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// genqlient resolves the generated package inside the SDK module.
	t.Chdir(filepath.Dir(configPath))
	config, err := generate.ReadAndValidateConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, glob := range config.Operations {
		// The config's globs are <dir>/**/*.graphql or <dir>/*.graphql.
		dir, _, recursive := strings.Cut(glob, "/**/")
		if !recursive {
			dir = filepath.Dir(glob)
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && path != dir && !recursive {
				return filepath.SkipDir
			}
			if !d.IsDir() && filepath.Ext(path) == ".graphql" {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(files)
	files = slices.Compact(files)
	if len(files) < 2 {
		t.Fatalf("operations %v matched %v", config.Operations, files)
	}
	combined := filepath.Join(t.TempDir(), "operations.graphql")
	config.Operations = []string{combined}

	generateIn := func(order []string) []byte {
		var doc bytes.Buffer
		for _, name := range order {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			doc.Write(data)
			doc.WriteString("\n")
		}
		if err := os.WriteFile(combined, doc.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := generate.Generate(config)
		if err != nil {
			t.Fatal(err)
		}
		return out[config.Generated]
	}
	forward := generateIn(files)
	backward := slices.Clone(files)
	slices.Reverse(backward)
	reversed := generateIn(backward)
	if !bytes.Equal(forward, reversed) {
		t.Fatalf("generated code depends on operation order:\n%s", lineDiff(forward, reversed))
	}
}

// lineDiff lists the lines only one of a and b has.
func lineDiff(a, b []byte) string {
	count := map[string]int{}
	for _, l := range bytes.Split(a, []byte("\n")) {
		count[string(l)]++
	}
	for _, l := range bytes.Split(b, []byte("\n")) {
		count[string(l)]--
	}
	var out bytes.Buffer
	for _, l := range bytes.Split(a, []byte("\n")) {
		if count[string(l)] > 0 {
			out.WriteString("- " + string(l) + "\n")
			count[string(l)] = 0
		}
	}
	for _, l := range bytes.Split(b, []byte("\n")) {
		if count[string(l)] < 0 {
			out.WriteString("+ " + string(l) + "\n")
			count[string(l)] = 0
		}
	}
	return out.String()
}
