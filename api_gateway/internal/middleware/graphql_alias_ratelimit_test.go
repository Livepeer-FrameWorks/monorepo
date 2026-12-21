package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
	"github.com/vektah/gqlparser/v2/ast"
)

func aliased(field string, count int) string {
	var selections strings.Builder
	for i := range count {
		fmt.Fprintf(&selections, " a%d: %s", i, field)
	}
	return selections.String()
}

// One GraphQL document can carry one call per alias, so the caller's rate
// limit is charged per call: the number of requests a full bucket admits falls
// by the number of calls in each.
func TestRateLimitChargesEveryAliasedCall(t *testing.T) {
	const limit, burst = 40, 10
	for name, tc := range map[string]struct {
		query    string
		wantCost int
	}{
		"single mutation":            {`mutation { walletLogin(input: {}) { __typename } }`, 1},
		"aliased mutation":           {"mutation {" + aliased("walletLogin(input: {}) { __typename }", 10) + " }", 10},
		"distinct mutations":         {`mutation { createStream { id } createClip { id } }`, 2},
		"aliases behind a fragment":  {"mutation { ...F } fragment F on Mutation {" + aliased("createStream { id }", 10) + " }", 10},
		"distinct query fields":      {`{ me { id } streams { id } clusters { id } }`, 1},
		"aliased query field":        {"{ me { id }" + aliased("node(id: 1) { id }", 10) + " }", 10},
		"same key merges":            {`{ node(id: 1) { id } node(id: 1) { __typename } }`, 1},
		"more calls than the bucket": {"mutation {" + aliased("createStream { id }", limit+burst+1) + " }", limit + burst + 1},
	} {
		t.Run(name, func(t *testing.T) {
			rl := newTestRateLimiter(t)
			defer rl.Stop()
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.POST("/graphql", func(c *gin.Context) { c.Set(string(ctxkeys.KeyTenantID), "tenant-a") },
				RateLimitMiddlewareWithX402(rl, func(string) (int, int) { return limit, burst }, nil, nil, nil, nil, nil),
				func(c *gin.Context) { c.Status(http.StatusOK) })
			body, err := json.Marshal(map[string]string{"query": tc.query})
			if err != nil {
				t.Fatal(err)
			}
			admitted := 0
			for range limit + burst + 5 {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", bytes.NewReader(body)))
				if rec.Code == http.StatusOK {
					admitted++
				}
			}
			if want := (limit + burst) / tc.wantCost; admitted != want {
				t.Fatalf("a bucket of %d admitted %d requests, want %d", limit+burst, admitted, want)
			}
		})
	}
}

func TestWebSocketRateLimitChargesEveryAliasedCall(t *testing.T) {
	const limit, burst = 40, 10
	rl := newTestRateLimiter(t)
	defer rl.Stop()
	mw := GraphQLOperationRateLimit(rl, func(string) (int, int) { return limit, burst })
	set := ast.SelectionSet{}
	for i := range 10 {
		set = append(set, &ast.Field{Alias: fmt.Sprintf("a%d", i), Name: "createStream"})
	}
	ctx := graphql.WithOperationContext(context.WithValue(context.Background(), ctxkeys.KeyTenantID, "tenant-a"),
		&graphql.OperationContext{Operation: &ast.OperationDefinition{Operation: ast.Mutation, SelectionSet: set}})
	admitted := 0
	for range limit + burst {
		if runOp(mw, ctx) {
			admitted++
		}
	}
	if want := (limit + burst) / 10; admitted != want {
		t.Fatalf("a bucket of %d admitted %d operations of 10 calls, want %d", limit+burst, admitted, want)
	}
}
