package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeActivitySource struct {
	calls []string
	resp  *periscopepb.ListAccountActivityResponse
}

func (f *fakeActivitySource) RecordSignalsRead(context.Context) error {
	f.calls = append(f.calls, "record")
	return nil
}

func (f *fakeActivitySource) AccountActivity(context.Context, *periscopepb.ListAccountActivityRequest) (*periscopepb.ListAccountActivityResponse, error) {
	f.calls = append(f.calls, "read")
	return f.resp, nil
}

func activityPage() *periscopepb.ListAccountActivityResponse {
	at := timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return &periscopepb.ListAccountActivityResponse{
		Since: at, Until: at, NextCursor: "next", NotRecorded: []string{"webhook endpoints that are created"},
		Events: []*periscopepb.AccountActivity{
			{OccurredAt: at, TenantId: sigTenantA, Action: "sign_in", Result: "refused", Network: "192.0.2.0/24", Detail: "password", Count: 1},
			{OccurredAt: at, Action: "signup.refused", Result: "refused", Network: "192.0.2.0/24", Detail: "signup/email signup_paused", Count: 7},
		},
	}
}

func TestAdminActivityPrintsThePageAndItsGaps(t *testing.T) {
	src := &fakeActivitySource{resp: activityPage()}
	var text, asJSON bytes.Buffer
	if err := runAdminActivity(t.Context(), &text, src, "jwt", nil, false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(src.calls, " ") != "record read" {
		t.Fatalf("calls = %v, want the read recorded first", src.calls)
	}
	for _, want := range []string{"2026-01-02T03:04:05Z", sigTenantA, "sign_in", "refused", "192.0.2.0/24", "signup/email signup_paused", "7", "--cursor next", "Not recorded:", "webhook endpoints"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("output misses %q:\n%s", want, text.String())
		}
	}
	if err := runAdminActivity(t.Context(), &asJSON, src, "jwt", nil, true); err != nil || !strings.Contains(asJSON.String(), `"signup.refused"`) {
		t.Fatalf("JSON = %s, %v", asJSON.String(), err)
	}
	src.calls = nil
	if err := runAdminActivity(t.Context(), &text, src, "", nil, false); err == nil || len(src.calls) != 0 {
		t.Fatalf("ran without an operator session: %v, %v", err, src.calls)
	}
}

func TestAccountActivityRequest(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	req, err := accountActivityRequest(activityFlags{since: "2h", limit: 50, tenant: sigTenantA, action: "sign_in", result: "refused"}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if req.GetUntil().AsTime() != now.Add(-5*time.Minute) || req.GetUntil().AsTime().Sub(req.GetSince().AsTime()) != 2*time.Hour ||
		req.GetLimit() != 50 || req.GetTenantId() != sigTenantA || req.GetAction() != "sign_in" || req.GetResult() != "refused" {
		t.Fatalf("request = %v", req)
	}
	for name, flags := range map[string]activityFlags{
		"limit too high": {since: "1h", limit: 1001}, "bad since": {since: "later", limit: 1},
		"inverted": {since: "2026-01-02T12:00:00Z", until: "2026-01-02T11:00:00Z", limit: 1},
	} {
		if _, err := accountActivityRequest(flags, false, now); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := accountActivityRequest(activityFlags{cursor: "c"}, true, now); err == nil {
		t.Error("a cursor was combined with a filter")
	}
}
