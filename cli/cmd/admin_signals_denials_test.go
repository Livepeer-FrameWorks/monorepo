package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeDenialsSource struct {
	calls     []string
	recordErr error
	jwt       string
	resp      *periscopepb.ListAuthorizationDenialsResponse
}

func (f *fakeDenialsSource) RecordSignalsRead(context.Context) error {
	f.calls = append(f.calls, "record")
	return f.recordErr
}

func (f *fakeDenialsSource) AuthorizationDenials(ctx context.Context, _ *periscopepb.ListAuthorizationDenialsRequest) (*periscopepb.ListAuthorizationDenialsResponse, error) {
	f.calls = append(f.calls, "read")
	f.jwt = ctxkeys.GetJWTToken(ctx)
	return f.resp, nil
}

func denialsPage(next string, dropped uint64, settling bool) *periscopepb.ListAuthorizationDenialsResponse {
	return &periscopepb.ListAuthorizationDenialsResponse{
		Since: timestamppb.New(signalsNow.Add(-time.Hour)), Until: timestamppb.New(signalsNow), Page: 1, PageCount: 1,
		NextCursor: next, Dropped: dropped, Settling: settling,
		Denials: []*periscopepb.PlatformAuthorizationDenial{{
			EventId: "0193a6b4-8f00-7000-8000-000000000001", OccurredAt: timestamppb.New(signalsNow.Add(-time.Minute + 7*time.Millisecond)), TenantId: sigTenantA,
			PrincipalType: "api_token", PrincipalRef: "caller-ref", Action: "mcp:tools/call:manage_node", Result: "denied", TargetClass: "other_tenant", TargetRef: "target-ref",
		}},
	}
}

func TestAdminSignalsDenialsJSON(t *testing.T) {
	src := &fakeDenialsSource{resp: denialsPage("", 0, false)}
	var buf bytes.Buffer
	if err := runAuthorizationDenials(t.Context(), &buf, src, "jwt", &periscopepb.ListAuthorizationDenialsRequest{}, true); err != nil {
		t.Fatal(err)
	}
	if strings.Join(src.calls, " ") != "record read" || src.jwt != "jwt" {
		t.Fatalf("calls = %v with JWT %q, want the access recorded before an operator read", src.calls, src.jwt)
	}
	var got, want any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{
		"schema": "frameworks.authz-decisions/v1", "since": "2026-12-10T11:00:00.000Z", "until": "2026-12-10T12:00:00.000Z", "page": 1, "page_count": 1,
		"events": [{"event_id": "0193a6b4-8f00-7000-8000-000000000001", "time": "2026-12-10T11:59:00.007Z", "tenant_id": "`+sigTenantA+`",
			"principal_type": "api_token", "principal_ref": "caller-ref", "action": "mcp:tools/call:manage_node", "result": "denied",
			"target_class": "other_tenant", "target_ref": "target-ref"}],
		"next_cursor": "", "complete": true, "dropped": 0, "settling": false}`), &want); err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("page = %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestAdminSignalsDenialsCompleteness(t *testing.T) {
	for name, tc := range map[string]struct {
		resp     *periscopepb.ListAuthorizationDenialsResponse
		complete bool
		text     string
	}{
		"whole window":     {denialsPage("", 0, false), true, "Complete."},
		"more pages":       {denialsPage("next", 0, false), false, "Truncated. Next page: --cursor next"},
		"dropped refusals": {denialsPage("", 3, false), false, "3 more refusals"},
		"open window":      {denialsPage("", 0, true), false, "may still arrive"},
	} {
		var asJSON, asText bytes.Buffer
		src := &fakeDenialsSource{resp: tc.resp}
		if err := runAuthorizationDenials(t.Context(), &asJSON, src, "jwt", nil, true); err != nil {
			t.Fatal(err)
		}
		if err := runAuthorizationDenials(t.Context(), &asText, src, "jwt", nil, false); err != nil {
			t.Fatal(err)
		}
		var page authzDecisionsPage
		if err := json.Unmarshal(asJSON.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Complete != tc.complete || !strings.Contains(asText.String(), tc.text) {
			t.Errorf("%s: complete = %v, text:\n%s", name, page.Complete, asText.String())
		}
	}
}

func TestAdminSignalsDenialsRefusesUnrecordedReads(t *testing.T) {
	src := &fakeDenialsSource{recordErr: errors.New("history unavailable"), resp: denialsPage("", 0, false)}
	if err := runAuthorizationDenials(t.Context(), &bytes.Buffer{}, src, "jwt", nil, true); err == nil || strings.Join(src.calls, " ") != "record" {
		t.Fatalf("err = %v, calls = %v, want no read without a history entry", err, src.calls)
	}
	src = &fakeDenialsSource{}
	if err := runAuthorizationDenials(t.Context(), &bytes.Buffer{}, src, "", nil, true); err == nil || len(src.calls) != 0 {
		t.Fatalf("err = %v, calls = %v, want a refusal without an operator session", err, src.calls)
	}
}

func TestAuthorizationDenialsRequest(t *testing.T) {
	req, err := authorizationDenialsRequest("7d", "", "", 10, true, signalsNow)
	if err != nil {
		t.Fatal(err)
	}
	if end := signalsNow.Add(-5 * time.Minute); !req.GetUntil().AsTime().Equal(end) || !req.GetSince().AsTime().Equal(end.Add(-7*24*time.Hour)) || req.GetLimit() != 10 {
		t.Fatalf("request = %v", req)
	}
	if req, err = authorizationDenialsRequest("2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z", "", 10, true, signalsNow); err != nil || req.GetSince().AsTime().Day() != 1 || req.GetUntil().AsTime().Day() != 2 {
		t.Fatalf("absolute window = %v, %v", req, err)
	}
	if req, err = authorizationDenialsRequest("24h", "", "c", 1000, false, signalsNow); err != nil || req.GetCursor() != "c" || req.GetSince() != nil {
		t.Fatalf("cursor request = %v, %v", req, err)
	}
	for name, args := range map[string]struct {
		since, until, cursor string
		limit                int32
		given                bool
	}{
		"cursor with window": {"6h", "", "c", 10, true},
		"empty window":       {"2026-12-02T00:00:00Z", "2026-12-01T00:00:00Z", "", 10, true},
		"bad since":          {"yesterday", "", "", 10, true},
		"bad until":          {"24h", "today", "", 10, true},
		"bad limit":          {"24h", "", "", 0, true},
	} {
		if _, err := authorizationDenialsRequest(args.since, args.until, args.cursor, args.limit, args.given, signalsNow); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
