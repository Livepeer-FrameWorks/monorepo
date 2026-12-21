package graph

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_gateway/internal/middleware"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
)

type denialSink struct {
	decklog.Interface
	mu     sync.Mutex
	events []*ipcpb.ServiceEvent
}

func (s *denialSink) SendServiceEvent(event *ipcpb.ServiceEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *denialSink) SendServiceEventContext(_ context.Context, event *ipcpb.ServiceEvent) error {
	return s.SendServiceEvent(event)
}

// Refusals answered as typed data with HTTP 200 are recorded under the schema's
// field name, once per alias, and never under the client's operation name.
func TestRefusedRootFieldsAreRecorded(t *testing.T) {
	const node = "edge-named-by-the-caller"
	owner := matrixPrincipal("owner", "jwt", "owner")
	member := matrixPrincipal("member", "jwt", "member")
	setMode := `mutation NamedByTheCaller { a: setNodeMode(input: {nodeId: "` + node + `", mode: DRAINING}) { __typename } b: setNodeMode(input: {nodeId: "` + node + `-2", mode: DRAINING}) { __typename } }`
	for _, tc := range []struct {
		name      string
		principal idorAuthMode
		answer    codes.Code
		query     string
		want      []string // action result has-target
	}{
		{"typed errors from the service, per alias", owner, codes.PermissionDenied, setMode, []string{"setNodeMode denied true", "setNodeMode denied true"}},
		{"typed errors from Bridge's role check", member, codes.OK, setMode, []string{"setNodeMode denied true", "setNodeMode denied true"}},
		{"denial returned as a validation error", owner, codes.PermissionDenied,
			`mutation { createClusterInvite(input: {clusterId: "c-1", invitedTenantId: "` + idorTenantA + `"}) { __typename } }`, []string{"createClusterInvite denied true"}},
		{"not found", owner, codes.NotFound, `mutation { deleteStream(id: "` + idorTenantA + `") { __typename } }`, []string{"deleteStream not_found true"}},
		{"operator field as a top-level error", owner, codes.OK,
			`mutation { platformDisableAutomaticTopup(tenantId: "` + idorTenantA + `", reason: "x") { __typename } }`, []string{"platformDisableAutomaticTopup denied true"}},
		{"introspection", owner, codes.PermissionDenied, `{ __typename }`, nil},
		{"service outage", owner, codes.Unavailable,
			`mutation { createClusterInvite(input: {clusterId: "c-1", invitedTenantId: "` + idorTenantA + `"}) { __typename } }`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, rec := startIDORBackend(t)
			srv := newRealPathTestServer(idorServiceClients(t, addr))
			sink := &denialSink{}
			tracker := middleware.NewUsageTracker(middleware.UsageTrackerConfig{Decklog: sink, FlushInterval: time.Hour, ServiceTenantID: idorTenantA, DenialRefKey: []byte("k")})
			gql, ok := srv.handler.(*handler.Server)
			if !ok {
				t.Fatalf("handler is %T", srv.handler)
			}
			gql.AroundFields(middleware.AuthorizationDenialFields(tracker))
			rec.reset(tc.answer)
			if _, code := idorExecute(t, srv, tc.principal, tc.query, nil); code != 200 {
				t.Fatalf("HTTP %d", code)
			}
			tracker.Stop()
			var got []string
			for _, event := range sink.events {
				raw, err := protojson.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{node, idorTenantA, "NamedByTheCaller"} {
					if strings.Contains(string(raw), secret) {
						t.Errorf("event carries %q", secret)
					}
				}
				for _, d := range event.GetAuthorizationDenialBatch().GetDenials() {
					has := "false"
					if d.GetTargetRef() != "" {
						has = "true"
					}
					got = append(got, d.GetAction()+" "+d.GetResult()+" "+has)
				}
			}
			if strings.Join(got, ", ") != strings.Join(tc.want, ", ") {
				t.Errorf("recorded %q, want %q", got, tc.want)
			}
		})
	}
}
