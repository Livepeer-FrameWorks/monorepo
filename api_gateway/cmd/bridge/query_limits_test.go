package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/graph"
	"frameworks/api_gateway/graph/generated"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
)

// limitedGraphQLServer is the production schema with the production query
// limits and no resolvers: every case below is decided before a resolver runs.
func limitedGraphQLServer(t *testing.T) *httptest.Server {
	t.Helper()
	var complexity generated.ComplexityRoot
	graph.SetupComplexity(&complexity)
	h := handler.New(generated.NewExecutableSchema(generated.Config{Complexity: complexity}))
	installQueryLimits(h, 2000, 10, logging.NewLoggerWithService("bridge-test"))
	h.AddTransport(transport.POST{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

type graphQLTestResponse struct {
	Data   json.RawMessage   `json:"data"`
	Errors []json.RawMessage `json:"errors"`
	size   int
	took   time.Duration
}

func postGraphQL(t *testing.T, srv *httptest.Server, query string) graphQLTestResponse {
	t.Helper()
	body, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	var out graphQLTestResponse
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("decode response (%d bytes): %v", buf.Len(), err)
	}
	out.size = buf.Len()
	out.took = time.Since(start)
	return out
}

// The introspection query GraphiQL, Houdini and gqlgen clients send must keep
// working under the limits.
const standardIntrospectionQuery = `query IntrospectionQuery {
  __schema {
    queryType { name }
    mutationType { name }
    subscriptionType { name }
    types { ...FullType }
    directives { name description locations args { ...InputValue } }
  }
}
fragment FullType on __Type {
  kind name description
  fields(includeDeprecated: true) { name description args { ...InputValue } type { ...TypeRef } isDeprecated deprecationReason }
  inputFields { ...InputValue }
  interfaces { ...TypeRef }
  enumValues(includeDeprecated: true) { name description isDeprecated deprecationReason }
  possibleTypes { ...TypeRef }
}
fragment InputValue on __InputValue { name description type { ...TypeRef } defaultValue }
fragment TypeRef on __Type {
  kind name
  ofType { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name } } } } } } }
}`

func TestStandardIntrospectionQueryPassesQueryLimits(t *testing.T) {
	resp := postGraphQL(t, limitedGraphQLServer(t), standardIntrospectionQuery)
	if len(resp.Errors) > 0 {
		t.Fatalf("standard introspection query rejected: %s", resp.Errors[0])
	}
}

// Introspection is exempt from the complexity and depth limits, so a query
// that re-enters a type's field list through each field's type would multiply
// the schema's size by itself at every level. gqlparser's
// MaxIntrospectionDepth validation rule refuses it; this pins that rule
// through library upgrades.
func TestRecursiveIntrospectionIsRejected(t *testing.T) {
	srv := limitedGraphQLServer(t)
	cases := map[string]string{
		"schema types": `{ __schema { types { fields { type { fields { type { fields { type { fields { name } } } } } } } } } }`,
		"type in ordinary operation": `query Q { serverInfo { version } __type(name: "Query") {
			fields { type { fields { type { fields { type { name } } } } } } } }`,
		"through fragment": `query Q { __schema { types { ...F } } }
			fragment F on __Type { fields { type { possibleTypes { fields { type { name } } } } } }`,
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			resp := postGraphQL(t, srv, query)
			if len(resp.Errors) == 0 {
				t.Fatalf("recursive introspection accepted: %d-byte response in %s", resp.size, resp.took)
			}
			if resp.size > 64<<10 {
				t.Fatalf("rejection carried a %d-byte response", resp.size)
			}
		})
	}
}

// Without a token limit the parser and validator walk any document the
// transport accepts; repeating one field N times costs the overlap validator
// N squared comparisons while the scalar-free complexity stays zero.
func TestOversizedDocumentIsRejectedBeforeValidation(t *testing.T) {
	query := "{ serverInfo { " + strings.Repeat("version ", 40000) + "} }"
	resp := postGraphQL(t, limitedGraphQLServer(t), query)
	if len(resp.Errors) == 0 {
		t.Fatalf("40000-field document accepted after %s", resp.took)
	}
	if !strings.Contains(string(resp.Errors[0]), "token") {
		t.Fatalf("rejected for another reason after %s: %s", resp.took, resp.Errors[0])
	}
}

// A document whose fragments each spread the next one twice doubles in size
// per link once expanded. It is refused for that size, not walked.
func TestQueryLimitsRefuseFragmentFanout(t *testing.T) {
	srv := limitedGraphQLServer(t)
	for name, tc := range map[string]struct{ open, typeName, leaf string }{
		"object root":        {"query { ...F0 }", "Query", "serverInfo { version }"},
		"typename only":      {"query { ...F0 }", "Query", "__typename"},
		"introspection type": {"query { __schema { ...F0 } }", "__Schema", "description"},
	} {
		t.Run(name, func(t *testing.T) {
			var doc strings.Builder
			doc.WriteString(tc.open)
			const links = 40
			for i := range links {
				fmt.Fprintf(&doc, " fragment F%d on %s { ...F%d ...F%d }", i, tc.typeName, i+1, i+1)
			}
			fmt.Fprintf(&doc, " fragment F%d on %s { %s }", links, tc.typeName, tc.leaf)
			done := make(chan graphQLTestResponse, 1)
			go func() { done <- postGraphQL(t, srv, doc.String()) }()
			select {
			case resp := <-done:
				if len(resp.Errors) == 0 {
					t.Fatalf("data = %s, want the document refused", resp.Data)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the document was still being processed after 5s")
			}
		})
	}
}
