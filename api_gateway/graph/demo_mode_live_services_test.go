package graph

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"google.golang.org/grpc/codes"
)

// TestDemoModeMutationsNeverReachLiveServices sweeps every mutation as an
// authenticated tenant that asked for demo mode. Demo mode is read-only
// sandbox data, so a mutation answers from its demo branch or refuses; a call
// to a live service would change the caller's real tenant.
func TestDemoModeMutationsNeverReachLiveServices(t *testing.T) {
	addr, rec := startIDORBackend(t)
	srv := newRealPathTestServer(idorServiceClients(t, addr))
	demoMode := idorAuthMode{name: "demo", context: func(t *testing.T, ctx context.Context) context.Context {
		ctx = idorAuthModes[0].context(t, ctx)
		ctx = context.WithValue(ctx, ctxkeys.KeyDemoMode, true)
		return context.WithValue(ctx, ctxkeys.KeyReadOnly, true)
	}}
	var reached []string
	for _, field := range srv.schema.Mutation.Fields {
		if strings.HasPrefix(field.Name, "__") {
			continue
		}
		query, vars := idorFieldQuery(srv.schema, "mutation", field)
		rec.reset(codes.OK)
		idorExecute(t, srv, demoMode, query, vars)
		for _, call := range rec.take() {
			reached = append(reached, field.Name+" -> "+call.method)
		}
	}
	if len(reached) > 0 {
		sort.Strings(reached)
		t.Errorf("demo-mode mutations reached live services (%d):\n  %s", len(reached), strings.Join(reached, "\n  "))
	}
}
