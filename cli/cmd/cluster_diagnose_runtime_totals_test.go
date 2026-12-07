package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeRuntimeTotals struct {
	asked *periscopepb.DiagnoseStreamRuntimeTotalsRequest
	jwt   string
}

func (f *fakeRuntimeTotals) DiagnoseStreamRuntimeTotals(ctx context.Context, req *periscopepb.DiagnoseStreamRuntimeTotalsRequest) (*periscopepb.DiagnoseStreamRuntimeTotalsResponse, error) {
	f.asked = req
	f.jwt, _ = ctx.Value(ctxkeys.KeyJWTToken).(string)
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return &periscopepb.DiagnoseStreamRuntimeTotalsResponse{
		TenantId: req.GetTenantId(), Since: req.GetSince(), Truncated: true,
		SessionsCountedMoreThanOnce: 1, SpanSeconds: 300, RuntimeSeconds: 900,
		Sessions: []*periscopepb.StreamRuntimeSessionTotals{
			{NodeId: "edge-1", StreamId: "stream-1", StreamName: "live+abc", SessionKey: "end-a", ClusterId: "media-eu",
				StartedAt: timestamppb.New(start), EndedAt: timestamppb.New(start.Add(120 * time.Second)),
				Starts: 1, Ends: 2, SpanSeconds: 120, RuntimeSeconds: 120, RuntimeWindows: 1},
			{NodeId: "edge-1", StreamId: "stream-1", StreamName: "live+abc", SessionKey: "end-b", ClusterId: "media-eu",
				StartedAt: timestamppb.New(start.Add(time.Minute)), EndedAt: timestamppb.New(start.Add(240 * time.Second)),
				Starts: 1, Ends: 1, SpanSeconds: 180, RuntimeSeconds: 780, RuntimeWindows: 3,
				CountedMoreThanOnce: []string{"runtime_exceeds_span", "overlaps_session"}},
		},
	}, nil
}

// The runtime-totals diagnosis asks Periscope for one tenant's sessions since
// the given time with the operator's session, and prints per session its
// starts, ends, runtime against span and why it counts more than once.
func TestRuntimeTotalsDiagnosisShowsSessionsCountedMoreThanOnce(t *testing.T) {
	const tenant = "5eed0003-7a11-4e5e-8001-5eed00000001"
	src := &fakeRuntimeTotals{}
	var out bytes.Buffer
	before := time.Now()
	if err := runRuntimeTotalsDiagnose(t.Context(), &out, src, "operator-jwt", tenant, 48*time.Hour, 200, false); err != nil {
		t.Fatalf("runRuntimeTotalsDiagnose: %v", err)
	}
	if src.asked.GetTenantId() != tenant || src.asked.GetLimit() != 200 || src.jwt != "operator-jwt" {
		t.Fatalf("asked %+v with JWT %q, want the tenant, limit 200 and the operator session", src.asked, src.jwt)
	}
	if since := src.asked.GetSince().AsTime(); since.Before(before.Add(-48*time.Hour-time.Minute)) || since.After(before.Add(-48*time.Hour+time.Minute)) {
		t.Fatalf("since = %s, want 48h ago", since)
	}
	text := out.String()
	for _, want := range []string{
		"edge-1", "live+abc", "end-b", "starts=1 ends=1", "span=180s runtime=780s windows=3",
		"counted more than once: runtime_exceeds_span, overlaps_session",
		"1 of 2 sessions counted more than once", "span 300s, runtime 900s",
		"more sessions than --limit",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}

	var jsonOut bytes.Buffer
	if err := runRuntimeTotalsDiagnose(t.Context(), &jsonOut, src, "operator-jwt", tenant, time.Hour, 0, true); err != nil {
		t.Fatalf("json: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil || decoded["sessions_counted_more_than_once"] == nil {
		t.Fatalf("json output = %s, %v", jsonOut.String(), err)
	}

	refused := []struct {
		name, jwt, tenant string
		since             time.Duration
		limit             int
	}{
		{"no session", "", tenant, time.Hour, 0},
		{"bad tenant", "jwt", "tenant-1", time.Hour, 0},
		{"bad since", "jwt", tenant, 0, 0},
		{"negative limit", "jwt", tenant, time.Hour, -1},
	}
	for _, c := range refused {
		src.asked = nil
		if err := runRuntimeTotalsDiagnose(t.Context(), &out, src, c.jwt, c.tenant, c.since, c.limit, false); err == nil || src.asked != nil {
			t.Fatalf("%s: err = %v, asked = %v; want a refusal before any read", c.name, err, src.asked)
		}
	}
}

func TestClusterDiagnoseHasRuntimeTotals(t *testing.T) {
	cmd, _, err := newClusterDiagnoseCmd().Find([]string{"runtime-totals"})
	if err != nil || cmd.Name() != "runtime-totals" {
		t.Fatalf("cluster diagnose runtime-totals: %v", err)
	}
	for _, flag := range []string{"tenant-id", "since", "limit"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("runtime-totals lacks --%s", flag)
		}
	}
}
