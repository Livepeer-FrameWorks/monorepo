package main

import (
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
)

func TestDefaultOperationsPreserveNestedInputDefaults(t *testing.T) {
	schema := mustSchema(t, `
enum Mode { NEAR FAR }
input Limits {
  threshold: Int! = 500
  mode: Mode! = NEAR
  labels: [String!]! = []
  next: Limits
}
input Envelope { limits: [Limits!]! }
type Query { inspect(input: Envelope!): String! }
`)
	files, _, err := generateDefaultOps(schema, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	query := files[generatedOpsDir+"/queries.graphql"]
	previous := -1
	for _, field := range []struct{ name, annotation string }{
		{"Limits.labels", `# @genqlient(for: "Limits.labels", omitempty: true)`},
		{"Limits.mode", `# @genqlient(for: "Limits.mode", omitempty: true, pointer: true)`},
		{"Limits.threshold", `# @genqlient(for: "Limits.threshold", omitempty: true, pointer: true)`},
	} {
		annotation := field.annotation
		index := strings.Index(query, annotation)
		if strings.Count(query, annotation) != 1 || index <= previous {
			t.Fatalf("nested defaults must be annotated once in sorted order; missing or misplaced %s in:\n%s", field.name, query)
		}
		previous = index
	}
	if strings.Contains(query, `for: "Envelope.limits"`) || strings.Contains(query, `for: "Limits.next"`) {
		t.Fatalf("fields without defaults received default annotations:\n%s", query)
	}
}

// genqlient builds an input type from the first operation that uses it, in an order that varies
// between runs, so a hand-written operation must carry the same input-field directives as the
// generated ones.
func TestEveryOperationCarriesTheInputFieldDirectives(t *testing.T) {
	schema := mustSchema(t, `
input ConnectionInput { first: Int = 50 after: String }
input TopupInput { threshold: Int! = 500 }
type Query { streams(page: ConnectionInput): [String!]! clips(page: ConnectionInput): [String!]! }
type Mutation { setTopup(input: TopupInput!): Boolean! }
`)
	hand := []*ast.Source{{Name: "pkg/graphql/public/queries/hand.graphql", Input: `
query ListStreams($page: ConnectionInput) { streams(page: $page) }

# @genqlient(for: "TopupInput.threshold", omitempty: true)
mutation SetTopup(
  $input: TopupInput!
) { setTopup(input: $input) }
`}}
	handOps, err := parseOperations(schema, hand)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := generateDefaultOps(schema, handOps, nil)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := inputDirectiveProblems(schema, append(hand, generatedSources(files)...), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`ListStreams (pkg/graphql/public/queries/hand.graphql): missing # @genqlient(for: "ConnectionInput.first", omitempty: true)`,
		`ListStreams (pkg/graphql/public/queries/hand.graphql): put each variable on its own line below the operation name`,
		`SetTopup (pkg/graphql/public/queries/hand.graphql): missing # @genqlient(for: "TopupInput.threshold", omitempty: true, pointer: true)`,
		`SetTopup (pkg/graphql/public/queries/hand.graphql): unexpected # @genqlient(for: "TopupInput.threshold", omitempty: true)`,
	}
	if strings.Join(problems, "\n") != strings.Join(want, "\n") {
		t.Fatalf("problems:\n%s\nwant:\n%s", strings.Join(problems, "\n"), strings.Join(want, "\n"))
	}
}
