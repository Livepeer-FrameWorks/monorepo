package middleware

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// fanoutDocument selects root once, behind a chain of fragments that each
// spread the next one twice, so the expanded selection doubles per link.
func fanoutDocument(operation, root string, links int) string {
	var doc strings.Builder
	fmt.Fprintf(&doc, "%s { ...F0 }\n", operation)
	for i := range links {
		fmt.Fprintf(&doc, "fragment F%d on Root { ...F%d ...F%d }\n", i, i+1, i+1)
	}
	fmt.Fprintf(&doc, "fragment F%d on Root { %s }\n", links, root)
	return doc.String()
}

// Root-field classification runs before authentication and before the
// complexity limit, so a short document must not be able to buy unbounded
// work through its fragments.
func TestRootFieldClassificationRefusesFragmentFanout(t *testing.T) {
	query := fanoutDocument("query", "serverInfo { version }", 40)
	for name, classify := range map[string]func() bool{
		"allowlist": func() bool { return isAllowlistedOperation(query, "") },
		"top-level fields": func() bool {
			_, fields, _ := parseGraphQLTopLevelFields(query, "")
			return len(fields) != 0
		},
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan bool, 1)
			go func() { done <- classify() }()
			select {
			case ok := <-done:
				if ok {
					t.Fatal("a document over the selection limit was classified")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("classification still running after 5s")
			}
		})
	}
}

func TestExpandedSelections(t *testing.T) {
	for name, tc := range map[string]struct {
		query string
		want  int
	}{
		"fields":            {"{ a b { c } }", 3},
		"inline fragment":   {"{ ... on Root { a } }", 2},
		"spread used twice": {"{ ...F ...F } fragment F on Root { a b }", 8},
		"cycle":             {"{ ...F } fragment F on Root { a ...F }", 7},
		"under the limit":   {fanoutDocument("query", "a", 10), 9190},
		"over the limit":    {fanoutDocument("query", "a", 40), MaxGraphQLSelections + 1},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := parser.ParseQuery(&ast.Source{Input: tc.query})
			if err != nil {
				t.Fatal(err)
			}
			if got := expandedSelections(doc); got != tc.want {
				t.Fatalf("expandedSelections = %d, want %d", got, tc.want)
			}
		})
	}
}
