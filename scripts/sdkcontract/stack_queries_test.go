package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/vektah/gqlparser/v2"
)

// The stack scenarios and the sweep talk to the gateway through literal
// GraphQL documents: a single-quoted shell argument to gql/gql_ok, or a plain
// Python string passed to .gql(). Python f-strings are left out, since their
// braces are interpolation.
var stackQueryPatterns = map[string]*regexp.Regexp{
	".sh": regexp.MustCompile(`\bgql(?:_ok)?\s+'((?:query|mutation)\b[^']*)'`),
	".py": regexp.MustCompile(`\.gql\(\s*"((?:query|mutation)\b[^"]*)"`),
}

func TestStackScriptQueriesValidate(t *testing.T) {
	schema, err := loadFullSchema("../..", headRef)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../../scripts/stack/*")
	if err != nil {
		t.Fatal(err)
	}
	scenarios, err := filepath.Glob("../../scripts/stack/scenarios/*")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, path := range append(files, scenarios...) {
		pattern, ok := stackQueryPatterns[filepath.Ext(path)]
		if !ok {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range pattern.FindAllStringSubmatch(string(raw), -1) {
			checked++
			if _, problems := gqlparser.LoadQueryWithRules(schema, match[1], nil); len(problems) > 0 {
				t.Errorf("%s: %q does not validate against the schema: %s", filepath.Base(path), match[1], problems)
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no GraphQL documents in the stack scripts")
	}
}
