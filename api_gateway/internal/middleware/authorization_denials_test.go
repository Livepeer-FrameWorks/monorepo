package middleware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	denialActor    = "5eed0005-7a11-4e5e-8001-5eed0000000a"
	denialOther    = "5eed0005-7a11-4e5e-8001-5eed0000000b"
	denialPlatform = "5eed0005-7a11-4e5e-8001-5eed000000ff"
	denialNodeUUID = "5eed0005-7a11-4e5e-8001-5eed00000101"
	denialStream   = "5eed0005-7a11-4e5e-8001-5eed00000201"
	denialMissing  = "5eed0005-7a11-4e5e-8001-5eed00000fff"
)

type denialQuartermaster struct {
	quartermaster.Interface
	fail bool
}

func (q denialQuartermaster) GetNodeOwner(ctx context.Context, id string) (*quartermasterpb.NodeOwnerResponse, error) {
	if ctxkeys.GetTenantID(ctx) != "" || ctxkeys.GetJWTToken(ctx) != "" {
		return nil, status.Error(codes.Internal, "lookup carried the caller's identity")
	}
	if q.fail {
		return nil, status.Error(codes.Unavailable, "down")
	}
	owners := map[string]string{"edge-own": denialActor, "edge-foreign": denialOther, denialNodeUUID: denialOther, "edge-platform": denialPlatform, "edge-unowned": ""}
	owner, ok := owners[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "Node not found")
	}
	if id == denialNodeUUID {
		id = "edge-foreign"
	}
	return &quartermasterpb.NodeOwnerResponse{NodeId: id, OwnerTenantId: &owner}, nil
}

type denialCommodore struct{ commodore.Interface }

func (denialCommodore) ResolveIdentifier(_ context.Context, id string) (*commodorepb.ResolveIdentifierResponse, error) {
	if id == denialStream || id == "playback-foreign" {
		return &commodorepb.ResolveIdentifierResponse{Found: true, TenantId: denialOther, StreamId: denialStream}, nil
	}
	return &commodorepb.ResolveIdentifierResponse{}, nil
}

func denialTracker(t *testing.T, sink *recordingDecklog, qm denialQuartermaster) *UsageTracker {
	t.Helper()
	ut := NewUsageTracker(UsageTrackerConfig{
		Decklog: sink, FlushInterval: time.Hour, SourceNode: "bridge-test", ServiceTenantID: denialPlatform,
		DenialRefKey: []byte("denial-test-key"),
		TargetOwners: &DenialTargetOwners{Clients: &clients.ServiceClients{Quartermaster: qm, Commodore: denialCommodore{}}},
	})
	t.Cleanup(ut.Stop)
	return ut
}

func denialContext(t *testing.T, authType string) context.Context {
	ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, denialActor)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-secret-id")
	return context.WithValue(ctx, ctxkeys.KeyAuthType, authType)
}

func denialBatches(sink *recordingDecklog) (batches []*ipcpb.AuthorizationDenialBatch) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, event := range sink.delivered {
		if event.GetEventType() == serviceevents.AuthorizationDenialBatch {
			batches = append(batches, event.GetAuthorizationDenialBatch())
		}
	}
	return batches
}

// The record says whose resource was named, whatever the caller was told, and
// one resource has one reference however it was addressed.
func TestAuthorizationDenialClassifiesTheTarget(t *testing.T) {
	denied, missing := Refusal{Result: RefusalDenied, ByService: true}, Refusal{Result: RefusalNotFound, ByService: true}
	sink := &recordingDecklog{}
	ut := denialTracker(t, sink, denialQuartermaster{})
	cases := []struct {
		name, action string
		refusal      Refusal
		args         map[string]any
		result       string
		class        string
	}{
		{"own node", "setNodeMode", denied, map[string]any{"input": map[string]any{"nodeId": "edge-own"}}, "denied", "own"},
		{"foreign node", "setNodeMode", denied, map[string]any{"input": map[string]any{"nodeId": "edge-foreign"}}, "denied", "other_tenant"},
		{"foreign node by global ID", "setNodeMode", missing, map[string]any{"input": map[string]any{"nodeId": globalid.Encode(globalid.TypeInfrastructureNode, denialNodeUUID)}}, "denied", "other_tenant"},
		{"foreign node by MCP argument", "mcp:tools/call:get_node", missing, map[string]any{"node_id": denialNodeUUID}, "denied", "other_tenant"},
		{"platform node", "openMistAdminSession", denied, map[string]any{"input": map[string]any{"nodeId": "edge-platform"}}, "denied", "platform"},
		{"node without owner", "openMistAdminSession", denied, map[string]any{"input": map[string]any{"nodeId": "edge-unowned"}}, "denied", "platform"},
		{"missing node, refused by the service", "openMistAdminSession", denied, map[string]any{"input": map[string]any{"nodeId": "edge-missing"}}, "not_found", "unknown"},
		{"missing node, refused by Bridge", "openMistAdminSession", Refusal{Result: RefusalDenied}, map[string]any{"input": map[string]any{"nodeId": "edge-missing"}}, "denied", "unknown"},
		{"foreign stream", "deleteStream", missing, map[string]any{"id": denialStream}, "denied", "other_tenant"},
		{"foreign stream by playback ID", "testPlaybackAccess", missing, map[string]any{"input": map[string]any{"playbackId": "playback-foreign"}}, "denied", "other_tenant"},
		{"missing stream", "deleteStream", missing, map[string]any{"id": globalid.Encode(globalid.TypeStream, denialMissing)}, "not_found", "unknown"},
		{"clip row ID the catalog cannot prove absent", "deleteClip", missing, map[string]any{"id": denialMissing}, "not_found", "none"},
		{"kind without an owner lookup", "revokeSigningKey", missing, map[string]any{"id": denialMissing}, "not_found", "none"},
		{"no target", "platformAdjustBalance", denied, nil, "denied", "none"},
	}
	for _, tc := range cases {
		ut.RecordAuthorizationDenial(denialContext(t, "jwt"), tc.action, true, tc.refusal, DenialTargetFromArguments(tc.action, tc.args))
	}
	ut.flush()
	batches := denialBatches(sink)
	if len(batches) != 1 || len(batches[0].GetDenials()) != len(cases) {
		t.Fatalf("batches = %v, want one with %d records", batches, len(cases))
	}
	refs := map[string]string{}
	for i, tc := range cases {
		got := batches[0].GetDenials()[i]
		if got.GetAction() != tc.action || got.GetResult() != tc.result || got.GetTargetClass() != tc.class {
			t.Errorf("%s: %s %s/%s, want %s/%s", tc.name, got.GetAction(), got.GetResult(), got.GetTargetClass(), tc.result, tc.class)
		}
		if (got.GetTargetRef() == "") != (tc.args == nil) || got.GetEventId() == "" || got.GetOccurredAtMs() == 0 || got.GetTenantId() != denialActor || got.GetPrincipalType() != "user_session" {
			t.Errorf("%s: record = %v", tc.name, got)
		}
		refs[tc.name] = got.GetTargetRef()
	}
	if refs["foreign node"] != refs["foreign node by global ID"] || refs["foreign node"] != refs["foreign node by MCP argument"] || refs["foreign stream"] != refs["foreign stream by playback ID"] {
		t.Errorf("one resource has several references: %v", refs)
	}
	if refs["foreign node"] == refs["platform node"] || refs["missing stream"] == refs["foreign stream"] {
		t.Errorf("two resources share a reference: %v", refs)
	}
	raw, err := protojson.Marshal(batches[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"edge-", denialOther, denialNodeUUID, denialStream, denialMissing, "playback-foreign", "user-secret-id"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("record carries %q", secret)
		}
	}
}

// A failed lookup leaves the class open instead of claiming an owner.
func TestAuthorizationDenialLeavesAnUnresolvedOwnerOpen(t *testing.T) {
	sink := &recordingDecklog{}
	ut := denialTracker(t, sink, denialQuartermaster{fail: true})
	ut.RecordAuthorizationDenial(denialContext(t, "api_token"), "setNodeMode", true, Refusal{Result: RefusalDenied, ByService: true}, NewDenialTarget("setNodeMode", "node", "edge-foreign"))
	ut.flush()
	got := denialBatches(sink)[0].GetDenials()[0]
	if got.GetTargetClass() != "none" || got.GetTargetRef() == "" || got.GetResult() != "denied" || got.GetPrincipalType() != "api_token" {
		t.Fatalf("record = %v", got)
	}
}

// Refused reads cannot crowd out refused writes, one tenant cannot crowd out
// another, and what is not recorded is counted.
func TestAuthorizationDenialsAreBoundedPerTenant(t *testing.T) {
	sink := &recordingDecklog{}
	ut := denialTracker(t, sink, denialQuartermaster{})
	denied := Refusal{Result: RefusalDenied}
	ctx := denialContext(t, "jwt")
	for range maxTenantReadsPerWindow + 7 {
		ut.RecordAuthorizationDenial(ctx, "stream", false, denied, DenialTarget{})
	}
	for range maxTenantWritesPerWindow + 5 {
		ut.RecordAuthorizationDenial(ctx, "deleteStream", true, denied, DenialTarget{})
	}
	ut.RecordAuthorizationDenial(context.WithValue(ctx, ctxkeys.KeyTenantID, denialOther), "deleteStream", true, denied, DenialTarget{})
	for _, skipped := range []context.Context{t.Context(), context.WithValue(ctx, ctxkeys.KeyDemoMode, true)} {
		ut.RecordAuthorizationDenial(skipped, "deleteStream", true, denied, DenialTarget{})
	}
	ut.flush()
	counts, dropped := map[string]int{}, map[string]uint32{}
	for _, batch := range denialBatches(sink) {
		if len(batch.GetDenials()) > maxDenialsPerServiceEvent {
			t.Fatalf("one event carries %d records", len(batch.GetDenials()))
		}
		for _, d := range batch.GetDenials() {
			counts[d.GetTenantId()+" "+d.GetAction()]++
		}
		for _, d := range batch.GetDropped() {
			dropped[d.GetTenantId()] += d.GetCount()
		}
	}
	if len(counts) != 3 || counts[denialActor+" stream"] != maxTenantReadsPerWindow || counts[denialActor+" deleteStream"] != maxTenantWritesPerWindow || counts[denialOther+" deleteStream"] != 1 {
		t.Fatalf("recorded = %v", counts)
	}
	if len(dropped) != 1 || dropped[denialActor] != 12 {
		t.Fatalf("dropped = %v, want 12 of the first tenant", dropped)
	}
}

func TestClassifyRefusal(t *testing.T) {
	byService := func(r RefusalResult) Refusal { return Refusal{Result: r, ByService: true} }
	for name, tc := range map[string]struct {
		err      error
		typed    string
		observed codes.Code
		want     Refusal
	}{
		"success":                          {nil, "", codes.OK, Refusal{}},
		"typed denial by Bridge":           {nil, "AuthError", codes.OK, Refusal{Result: RefusalDenied}},
		"denial rewritten as validation":   {nil, "ValidationError", codes.PermissionDenied, byService(RefusalDenied)},
		"plain validation error":           {nil, "ValidationError", codes.OK, Refusal{}},
		"typed not found":                  {nil, "NotFoundError", codes.NotFound, byService(RefusalNotFound)},
		"denial rewritten as not found":    {nil, "NotFoundError", codes.PermissionDenied, byService(RefusalDenied)},
		"Bridge scope check":               {fmt.Errorf("x: %w", ErrForbidden), "", codes.OK, Refusal{Result: RefusalDenied}},
		"Bridge authentication check":      {auth.ErrUnauthenticated, "", codes.OK, Refusal{Result: RefusalDenied}},
		"service status in the error":      {status.Error(codes.PermissionDenied, "no"), "", codes.PermissionDenied, byService(RefusalDenied)},
		"service answer hidden by message": {errors.New("failed"), "", codes.NotFound, byService(RefusalNotFound)},
		"outage":                           {status.Error(codes.Unavailable, "down"), "", codes.OK, Refusal{}},
	} {
		if got := ClassifyRefusal(tc.err, tc.typed, tc.observed); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
