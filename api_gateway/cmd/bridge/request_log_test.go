package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/graph"
	"frameworks/api_gateway/graph/generated"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/gin-gonic/gin"
)

func TestRequestLogNamesTheGraphQLFieldsWithoutTheCallersText(t *testing.T) {
	for name, tc := range map[string]struct{ query, want string }{
		"repeated under aliases": {`query secretName { secretAlias: serverInfo { version } other: serverInfo { version } }`, "serverInfo"},
		"refused argument":       {`{ resolveIngestEndpoint(streamKey: "sk_secret") { __typename } }`, "resolveIngestEndpoint"},
		"several fields":         {`{ serverInfo { version } resolveViewerEndpoint(contentId: "secret") { __typename } }`, "resolveViewerEndpoint,serverInfo"},
		"schema only":            {`{ __schema { queryType { name } } }`, "introspection"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := handler.New(generated.NewExecutableSchema(generated.Config{Resolvers: &graph.Resolver{}}))
			srv.AddTransport(transport.POST{})
			srv.Use(extension.Introspection{})
			srv.SetRecoverFunc(func(context.Context, any) error { return http.ErrAbortHandler })
			srv.AroundResponses(observeGraphQLResponse(nil))

			logs := &bytes.Buffer{}
			logger := logging.NewLogger()
			logger.SetOutput(logs)
			app := gin.New()
			app.Use(sharedmw.LoggingMiddleware(logger))
			app.POST("/graphql", func(c *gin.Context) {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyGinContext, c))
				srv.ServeHTTP(c.Writer, c.Request)
			})

			body, err := json.Marshal(map[string]string{"query": tc.query})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			app.ServeHTTP(httptest.NewRecorder(), req)

			var line map[string]any
			if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
				t.Fatalf("%v: %s", err, logs)
			}
			if line["graphql_fields"] != tc.want {
				t.Fatalf("graphql_fields = %v, want %q", line["graphql_fields"], tc.want)
			}
			if strings.Contains(strings.ToLower(logs.String()), "secret") {
				t.Fatalf("the log holds text the caller chose: %s", logs)
			}
		})
	}
}
