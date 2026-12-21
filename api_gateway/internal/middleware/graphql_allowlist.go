package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
)

// MaxGraphQLQueryTokens is the most lexical tokens Bridge parses in one
// GraphQL document, before or after authentication. The largest operation the
// clients send, with every fragment it spreads, is a few thousand tokens.
const MaxGraphQLQueryTokens = 15000

// MaxGraphQLSelections is the most selections a document may contain once
// every fragment spread is replaced by the fragment's own selections. A chain
// of fragments that each spread the next one twice doubles that number per
// link, so a short document can expand without bound; validation, complexity
// and root-field classification all walk the expanded form. A document that
// spreads each fragment a few times stays far below this.
const MaxGraphQLSelections = 4 * MaxGraphQLQueryTokens

var errGraphQLTooManySelections = fmt.Errorf("document exceeds %d selections once its fragments are expanded", MaxGraphQLSelections)

// parseBoundedGraphQL parses a document within the token limit and refuses
// one whose expansion exceeds MaxGraphQLSelections.
func parseBoundedGraphQL(query string) (*ast.QueryDocument, error) {
	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: query}, MaxGraphQLQueryTokens)
	if err != nil {
		return nil, err
	}
	if expandedSelections(doc) > MaxGraphQLSelections {
		return nil, errGraphQLTooManySelections
	}
	return doc, nil
}

// expandedSelections counts the document's selections with every fragment
// spread expanded, and each fragment definition once more because validation
// walks definitions too. It reads each fragment twice. The count stops growing just
// above MaxGraphQLSelections. A spread inside its own cycle adds nothing;
// validation rejects the cycle.
func expandedSelections(doc *ast.QueryDocument) int {
	fragments := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, fragment := range doc.Fragments {
		fragments[fragment.Name] = fragment
	}
	sizes := make(map[string]int, len(fragments))
	var count func(ast.SelectionSet) int
	count = func(set ast.SelectionSet) int {
		total := 0
		for _, selection := range set {
			total++
			switch node := selection.(type) {
			case *ast.Field:
				total += count(node.SelectionSet)
			case *ast.InlineFragment:
				total += count(node.SelectionSet)
			case *ast.FragmentSpread:
				size, known := sizes[node.Name]
				if fragment := fragments[node.Name]; !known && fragment != nil {
					sizes[node.Name] = 0
					size = count(fragment.SelectionSet)
					sizes[node.Name] = size
				}
				total += size
			}
			total = min(total, MaxGraphQLSelections+1)
		}
		return total
	}
	total := 0
	for _, op := range doc.Operations {
		total = min(total+count(op.SelectionSet), MaxGraphQLSelections+1)
	}
	for _, fragment := range doc.Fragments {
		total = min(total+count(fragment.SelectionSet), MaxGraphQLSelections+1)
	}
	return total
}

// GraphQLSelectionLimit refuses a document over MaxGraphQLSelections before
// gqlgen validates it.
type GraphQLSelectionLimit struct{}

var _ interface {
	graphql.HandlerExtension
	graphql.OperationParameterMutator
} = GraphQLSelectionLimit{}

func (GraphQLSelectionLimit) ExtensionName() string { return "SelectionLimit" }

func (GraphQLSelectionLimit) Validate(graphql.ExecutableSchema) error { return nil }

// MutateOperationParameters leaves a document that does not parse to gqlgen,
// which reports the position of the error.
func (GraphQLSelectionLimit) MutateOperationParameters(_ context.Context, request *graphql.RawParams) *gqlerror.Error {
	if _, err := parseBoundedGraphQL(request.Query); errors.Is(err, errGraphQLTooManySelections) {
		return gqlerror.Errorf("%s", err.Error())
	}
	return nil
}

// graphQLOperationCost is what one operation spends from its caller's rate
// limit. selections holds one root field name per response key, so a field
// repeated under aliases appears once per alias. Every mutation is charged,
// and a query is charged for each repeat of a field, because one document
// could otherwise carry as many calls as the complexity limit admits for the
// price of one. A query over distinct fields costs one, like the REST call a
// page load would make.
func graphQLOperationCost(operationType string, selections []string) int {
	distinct := make(map[string]struct{}, len(selections))
	calls := 0
	for _, name := range selections {
		if strings.HasPrefix(name, "__") {
			continue
		}
		calls++
		distinct[name] = struct{}{}
	}
	if operationType != string(ast.Mutation) && calls > 0 {
		calls -= len(distinct) - 1
	}
	return max(calls, 1)
}

var allowlistedOperations = []string{
	"resolveviewerendpoint",
	"resolveingestendpoint",
	"networkstatus",
	// networkSummary and livepeerNetwork aggregate public clusters and the
	// published Livepeer inventory without naming any account; their
	// diagnostics counterpart is not listed.
	"networksummary",
	"livepeernetwork",
	"orchestrator",
	"orchestratorinstances",
	"orchestratorperformanceseries",
	"orchestratorsconnection",
	"orchestratorvantages",
	// serverInfo carries only the release version and shipped feature slugs,
	// so clients can check support before they authenticate. Anonymous calls
	// fall in the public rate-limit bucket.
	"serverinfo",
}

// allowlistedMutationOperations is the set of write fields that may be
// invoked without a JWT. Each entry needs its own per-call credential —
// e.g. bootstrapEdge accepts a one-time bootstrap token in the input
// itself, validated server-side via Quartermaster.
var allowlistedMutationOperations = []string{"bootstrapedge", "walletlogin"}

var allowlistedOperationSet = toLowerSet(allowlistedOperations)
var allowlistedMutationSet = toLowerSet(allowlistedMutationOperations)

func toLowerSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, op := range items {
		out[strings.ToLower(op)] = struct{}{}
	}
	return out
}

// isAllowlistedQuery returns true when the GraphQL payload selects only
// allowlisted top-level fields for its operation type (read-only queries
// or the explicitly public-by-design mutations).
func isAllowlistedQuery(body []byte) bool {
	var req struct {
		Query         string `json:"query"`
		OperationName string `json:"operationName"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	return isAllowlistedOperation(req.Query, req.OperationName)
}

func isAllowlistedOperation(query, operationName string) bool {
	query = strings.TrimSpace(query)
	if query == "" {
		return false
	}

	doc, err := parseBoundedGraphQL(query)
	if err != nil {
		return false
	}

	op := selectGraphQLOperation(doc, operationName)
	if op == nil {
		return false
	}
	var allowed map[string]struct{}
	switch op.Operation {
	case ast.Query:
		allowed = allowlistedOperationSet
	case ast.Mutation:
		allowed = allowlistedMutationSet
	default:
		return false
	}

	fragments := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, fragment := range doc.Fragments {
		fragments[fragment.Name] = fragment
	}

	return selectionSetAllowlisted(op.SelectionSet, fragments, allowed, map[string]bool{})
}

func selectGraphQLOperation(doc *ast.QueryDocument, operationName string) *ast.OperationDefinition {
	if len(doc.Operations) == 0 {
		return nil
	}
	if operationName != "" {
		for _, op := range doc.Operations {
			if op.Name == operationName {
				return op
			}
		}
		if len(doc.Operations) == 1 {
			return doc.Operations[0]
		}
		return nil
	}
	if len(doc.Operations) == 1 {
		return doc.Operations[0]
	}
	return nil
}

// parseGraphQLTopLevelFields returns the operation type, its distinct root
// fields, and one root field name per response key.
func parseGraphQLTopLevelFields(query, operationName string) (operationType string, distinct, selections []string) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", nil, nil
	}
	doc, err := parseBoundedGraphQL(query)
	if err != nil {
		return "", nil, nil
	}
	op := selectGraphQLOperation(doc, operationName)
	if op == nil {
		return "", nil, nil
	}

	fragments := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, fragment := range doc.Fragments {
		fragments[fragment.Name] = fragment
	}
	byKey := &rootSelections{seenKeys: map[string]bool{}}
	if !collectGraphQLTopLevelFields(op.SelectionSet, fragments, map[string]bool{}, byKey) {
		return "", nil, nil
	}
	seenFields := make(map[string]bool, len(byKey.names))
	for _, name := range byKey.names {
		if !seenFields[name] {
			seenFields[name] = true
			distinct = append(distinct, name)
		}
	}
	return string(op.Operation), distinct, byKey.names
}

// rootSelections accumulates one field name per response key: selections that
// share a key merge into one call.
type rootSelections struct {
	seenKeys map[string]bool
	names    []string
}

func collectGraphQLTopLevelFields(selectionSet ast.SelectionSet, fragments map[string]*ast.FragmentDefinition, visiting map[string]bool, roots *rootSelections) bool {
	for _, selection := range selectionSet {
		switch node := selection.(type) {
		case *ast.Field:
			key := node.Alias
			if key == "" {
				key = node.Name
			}
			if !roots.seenKeys[key] {
				roots.seenKeys[key] = true
				roots.names = append(roots.names, node.Name)
			}
		case *ast.FragmentSpread:
			fragment := fragments[node.Name]
			if fragment == nil || visiting[node.Name] {
				return false
			}
			visiting[node.Name] = true
			if !collectGraphQLTopLevelFields(fragment.SelectionSet, fragments, visiting, roots) {
				return false
			}
			delete(visiting, node.Name)
		case *ast.InlineFragment:
			if !collectGraphQLTopLevelFields(node.SelectionSet, fragments, visiting, roots) {
				return false
			}
		default:
			return false
		}
	}
	return len(roots.names) > 0
}

func selectionSetAllowlisted(
	selectionSet ast.SelectionSet,
	fragments map[string]*ast.FragmentDefinition,
	allowed map[string]struct{},
	visited map[string]bool,
) bool {
	if len(selectionSet) == 0 {
		return false
	}
	for _, selection := range selectionSet {
		switch node := selection.(type) {
		case *ast.Field:
			fieldName := strings.ToLower(node.Name)
			if fieldName == "__typename" {
				continue
			}
			if _, ok := allowed[fieldName]; !ok {
				return false
			}
		case *ast.FragmentSpread:
			fragment := fragments[node.Name]
			if fragment == nil || visited[node.Name] {
				return false
			}
			visited[node.Name] = true
			ok := selectionSetAllowlisted(fragment.SelectionSet, fragments, allowed, visited)
			delete(visited, node.Name)
			if !ok {
				return false
			}
		case *ast.InlineFragment:
			if !selectionSetAllowlisted(node.SelectionSet, fragments, allowed, visited) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
