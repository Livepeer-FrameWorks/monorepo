package main

import (
	"reflect"
	"strings"
	"testing"
)

const workflow = `on: push
jobs:
  changes:
    steps:
      - id: filter
        with:
          filters: |
            go:
              - '**/*.go'
              - 'ansible/playbooks/**'
            frontend:
              - 'website/**'
`

func TestEntriesSkipFilesTheFilterAlreadyMatches(t *testing.T) {
	own, err := handWrittenEntries(workflow)
	if err != nil {
		t.Fatal(err)
	}
	got := entriesFor([]string{
		"ansible/playbooks/site.yml",
		"pkg/graphql/operations/queries/a.gql",
		"pkg/graphql/operations/queries/b.gql",
		"pkg/maintenance/maintenance.html",
		"pkg/mist/testdata/**",
		"pkg/mist/testdata/fixture.json",
		"pkg/database/sql/migrations/.gitkeep",
	}, own)
	want := []string{
		"pkg/database/sql/migrations/*.gitkeep",
		"pkg/graphql/operations/queries/*.gql",
		"pkg/maintenance/*.html",
		"pkg/mist/testdata/**",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}
}

func TestStagedBundleFilesMapToTheirTrackedSources(t *testing.T) {
	tracked := map[string]bool{
		"config/skipper/faq/a.md":   true,
		"ansible/ansible.cfg":       true,
		"pkg/mist/testdata/x.json":  true,
		"pkg/maintenance/page.html": true,
	}
	got := sourceFiles([]string{
		"cli/internal/runtimeassets/bundle/skipper/faq/a.md",
		"cli/internal/runtimeassets/bundle/ansible/ansible.cfg",
		"cli/internal/runtimeassets/bundle/ansible/generated.yml",
		"pkg/mist/testdata/**",
		"api_x/internal/build/testdata/**",
		"pkg/maintenance/page.html",
	}, tracked)
	want := []string{"config/skipper/faq/a.md", "ansible/ansible.cfg", "pkg/mist/testdata/**", "pkg/maintenance/page.html"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sources = %q, want %q", got, want)
	}
}

func TestGeneratedEntriesAreRewrittenInPlace(t *testing.T) {
	first, err := replaceGenerated(workflow, []string{"pkg/a/*.gql"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first, "              - 'ansible/playbooks/**'\n"+beginMarker+"              - 'pkg/a/*.gql'\n"+endMarker+"            frontend:\n") {
		t.Fatalf("generated block not at the end of the go filter:\n%s", first)
	}
	second, err := replaceGenerated(first, []string{"pkg/b/*.json"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second, "pkg/a/*.gql") || strings.Count(second, beginMarker) != 1 || !strings.Contains(second, "'pkg/b/*.json'") {
		t.Fatalf("generated block not replaced:\n%s", second)
	}
	own, err := handWrittenEntries(second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(own, []string{"**/*.go", "ansible/playbooks/**"}) {
		t.Errorf("hand-written entries = %q", own)
	}
}
