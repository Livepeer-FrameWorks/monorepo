package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const inspectTenant = "7e570000-0000-4000-8000-000000000001"

var inspectNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func inspectTS(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// fakeInspectSource answers every read with canned data and records the order
// of calls, so tests can check the access record comes first.
type fakeInspectSource struct {
	calls         []string
	recordErr     error
	billingErr    error
	signup        time.Time
	webhookURL    string
	apiPages      int
	apiUsageAfter []string
}

func (f *fakeInspectSource) RecordInspectRead(_ context.Context, tenantID string) error {
	f.calls = append(f.calls, "record:"+tenantID)
	return f.recordErr
}

func (f *fakeInspectSource) GetTenant(_ context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error) {
	f.calls = append(f.calls, "tenant")
	return &quartermasterpb.GetTenantResponse{Tenant: &quartermasterpb.Tenant{Id: tenantID, Name: "fresh-account", IsActive: true, DeploymentTier: "free", CreatedAt: inspectTS(f.signup)}}, nil
}

func (f *fakeInspectSource) ListTenantUsers(_ context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	f.calls = append(f.calls, "users")
	return &commodorepb.AdminListTenantUsersResponse{TenantId: req.GetTenantId(), Users: []*commodorepb.TenantUserEntry{{
		UserId: "u-1", Email: "", Role: "owner", IsActive: true, CreatedAt: inspectTS(f.signup),
		Wallets: []*commodorepb.TenantUserWallet{{ChainType: "ethereum", Address: "0xAbC", CreatedAt: inspectTS(f.signup)}},
	}}}, nil
}

func (f *fakeInspectSource) ListAccountHistory(_ context.Context, _ *commodorepb.AdminListAccountHistoryRequest) (*commodorepb.AdminListAccountHistoryResponse, error) {
	f.calls = append(f.calls, "history")
	return &commodorepb.AdminListAccountHistoryResponse{
		Entries:      []*commodorepb.OperatorAccountAuditEntry{{Action: "tenant_suspended", TargetId: inspectTenant, ActorUserId: "op-1", Reason: "review", CreatedAt: inspectTS(inspectNow.Add(-time.Hour))}},
		AccountState: &commodorepb.TenantAccountState{TenantId: inspectTenant, ClosureSync: "open", SuspendedAt: inspectTS(inspectNow.Add(-time.Hour)), SuspendedBy: "op-1"},
	}, nil
}

func (f *fakeInspectSource) DiagnoseBilling(_ context.Context, tenantID string) (*purserpb.DiagnoseBillingResponse, error) {
	f.calls = append(f.calls, "billing")
	if f.billingErr != nil {
		return nil, f.billingErr
	}
	return &purserpb.DiagnoseBillingResponse{TenantId: tenantID, Status: "active", Tier: "payg", BillingModel: "prepaid", StripeCustomerId: "cus_secret",
		Balances: []*purserpb.PrepaidBalance{{BalanceCents: 1234, Currency: "EUR"}}}, nil
}

func (f *fakeInspectSource) ListTenantStreams(_ context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	f.calls = append(f.calls, "streams")
	var streams []*commodorepb.TenantStreamEntry
	for i, name := range []string{"live_a", "live_b", "live_c"} {
		streams = append(streams, &commodorepb.TenantStreamEntry{StreamId: "s-" + name, InternalName: name, Title: name, IngestMode: "pull",
			CreatedAt: inspectTS(f.signup.Add(time.Duration(i+1) * time.Minute)), RecordingEnabled: i == 0, AlwaysOn: i == 1})
	}
	streams[0].ActiveClusterId, streams[0].NodeId = "media-eu-1", "edge-eu-1"
	return &commodorepb.AdminListTenantStreamsResponse{TenantId: req.GetTenantId(), Streams: streams}, nil
}

func (f *fakeInspectSource) GetTenantInventory(_ context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error) {
	f.calls = append(f.calls, "inventory")
	return &commodorepb.AdminGetTenantInventoryResponse{TenantId: req.GetTenantId(), Endpoints: []*commodorepb.TenantEndpoint{
		{Kind: "pull_source", Id: "s-live_a", StreamId: "s-live_a", Scheme: "rtsp", Host: "192.168.1.20:554", Enabled: true},
		{Kind: "pull_source", Id: "s-live_b", StreamId: "s-live_b", Scheme: "https-hls", Host: "abc.trycloudflare.com", Enabled: true},
		{Kind: "mist_source", Id: "s-live_c", StreamId: "s-live_c", Scheme: "ts-exec", Platform: "exec", Enabled: true},
		{Kind: "push_target", Id: "p-1", StreamId: "s-live_a", Scheme: "rtmp", Host: "a.rtmp.youtube.com", Enabled: true, Platform: "youtube", Status: "pushing"},
	}, Artifacts: []*commodorepb.TenantArtifactTotals{{Kind: "clip", Count: 2, SizeBytes: 2048, CreatedSince: 1}}}, nil
}

func (f *fakeInspectSource) ListAPITokens(_ context.Context, _ string, _ *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error) {
	f.calls = append(f.calls, "tokens")
	return &commodorepb.AdminListAPITokensResponse{Tokens: []*commodorepb.AdminAPITokenInfo{
		{Id: "t-1", TokenName: "bot-1", Status: "active", Permissions: []string{"streams:write"}, CreatedAt: inspectTS(f.signup.Add(5 * time.Minute))},
		{Id: "t-2", TokenName: "bot-2", Status: "active", Permissions: []string{"streams:write"}, CreatedAt: inspectTS(f.signup.Add(6 * time.Minute))},
	}}, nil
}

func (f *fakeInspectSource) DiagnoseWebhooks(_ context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error) {
	f.calls = append(f.calls, "webhooks")
	return &bosunpb.DiagnoseWebhooksResponse{TenantId: tenantID, Endpoints: []*bosunpb.WebhookEndpointDiagnosis{{Endpoint: &bosunpb.WebhookEndpoint{
		Id: "wh-1", Url: f.webhookURL, Status: bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED,
	}}}}, nil
}

func (f *fakeInspectSource) StreamsStatus(_ context.Context, _ string, ids []string) (*periscopepb.StreamsStatusResponse, error) {
	f.calls = append(f.calls, "status")
	return &periscopepb.StreamsStatusResponse{Statuses: map[string]*periscopepb.StreamStatusResponse{
		ids[0]: {StreamId: ids[0], Status: "live", StartedAt: inspectTS(inspectNow.Add(-10 * time.Minute))},
	}}, nil
}

func (f *fakeInspectSource) IngestSessions(_ context.Context, _ *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error) {
	f.calls = append(f.calls, "ingest")
	resp := &periscopepb.ListTenantIngestSessionsResponse{Ends: []*periscopepb.TenantIngestEnd{{StreamId: "s-live_a", StreamName: "live_a", NodeId: "edge-eu-1",
		StartedAt: inspectTS(inspectNow.Add(-2 * time.Hour)), EndedAt: inspectTS(inspectNow.Add(-time.Hour)), ClosedReason: "final", DownloadedBytes: 4096}}}
	for i, addr := range []string{"203.0.113.1", "203.0.113.2", "203.0.113.3", "203.0.113.4", "203.0.113.5"} {
		resp.Starts = append(resp.Starts, &periscopepb.TenantIngestStart{StartedAt: inspectTS(inspectNow.Add(-time.Duration(i) * time.Minute)), StreamId: "s-live_a",
			StreamName: "live_a", NodeId: "edge-eu-1", Protocol: "rtmp", SourceAddress: addr, CountryCode: []string{"NL", "DE", "US", "NL", "NL"}[i]})
	}
	resp.Starts[0].Protocol = "rtsp"
	return resp, nil
}

func (f *fakeInspectSource) TenantActivity(_ context.Context, tenantID string, _, _ time.Time) (*periscopepb.ListTenantActivityResponse, error) {
	f.calls = append(f.calls, "activity")
	return &periscopepb.ListTenantActivityResponse{Tenants: []*periscopepb.TenantActivity{{TenantId: tenantID, IngestHours: 3.5, ViewerHours: 1.25, EgressGb: 0.5, UniqueViewers: 7, ApiRequests: 42}}}, nil
}

func (f *fakeInspectSource) APIUsage(_ context.Context, _ string, _, _ time.Time, after *string) (*periscopepb.GetAPIUsageResponse, error) {
	f.calls = append(f.calls, "api")
	cursor := ""
	if after != nil {
		cursor = *after
	}
	f.apiUsageAfter = append(f.apiUsageAfter, cursor)
	page := len(f.apiUsageAfter)
	resp := &periscopepb.GetAPIUsageResponse{Records: []*periscopepb.APIUsageRecord{
		{AuthType: "api_token", OperationType: "mutation", OperationName: "CreateStream", RequestCount: 10, ErrorCount: 1},
		{AuthType: "jwt", OperationType: "query", OperationName: "GetStreams", RequestCount: 2},
	}}
	if page < f.apiPages {
		next := "c" + string(rune('0'+page))
		resp.Pagination = &commonpb.CursorPaginationResponse{HasNextPage: true, EndCursor: &next}
	}
	return resp, nil
}

func (f *fakeInspectSource) ContainmentServices() containmentServices {
	f.calls = append(f.calls, "containment")
	return newFakeContainment(inspectTenant).services()
}

func newFakeInspectSource() *fakeInspectSource {
	return &fakeInspectSource{signup: inspectNow.Add(-3 * time.Hour), webhookURL: "https://hooks.example.com/in/secret-path?token=hook-secret", apiPages: 2}
}

func runInspectJSON(t *testing.T, src *fakeInspectSource, check bool) (*tenantInspectReport, string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := runTenantInspect(t.Context(), &buf, src, "jwt", inspectTenant, tenantInspectOptions{Since: 7 * 24 * time.Hour, Check: check, JSON: true, Now: func() time.Time { return inspectNow }})
	report := &tenantInspectReport{}
	if decodeErr := json.Unmarshal(buf.Bytes(), report); decodeErr != nil {
		t.Fatalf("decode %q: %v", buf.String(), decodeErr)
	}
	return report, buf.String(), err
}

func TestTenantInspectCollectsEverySectionAfterRecordingAccess(t *testing.T) {
	src := newFakeInspectSource()
	report, raw, err := runInspectJSON(t, src, false)
	if err != nil {
		t.Fatal(err)
	}
	if src.calls[0] != "record:"+inspectTenant {
		t.Fatalf("first call = %s, want the access record", src.calls[0])
	}
	a := report.Account
	if a.Name != "fresh-account" || a.SignupMethod != "wallet" || !a.Active || a.BillingModel != "prepaid" || len(a.Balances) != 1 || a.Balances[0].Cents != 1234 ||
		a.SuspendedBy != "op-1" || len(a.Users) != 1 || a.Users[0].Wallets[0].Address != "0xAbC" {
		t.Fatalf("account = %+v", a)
	}
	if len(report.Streams) != 3 || report.Streams[0].Status != "live" || report.Streams[0].ClaimNodeID != "edge-eu-1" || !report.Streams[0].RecordingEnabled || !report.Streams[1].AlwaysOn {
		t.Fatalf("streams = %+v", report.Streams)
	}
	if len(report.Ingest.Starts) != 5 || report.Ingest.Starts[1].SourceAddress != "203.0.113.2" || report.Ingest.Ends[0].DownloadedBytes != 4096 {
		t.Fatalf("ingest = %+v", report.Ingest)
	}
	if len(report.Endpoints) != 5 {
		t.Fatalf("endpoints = %+v", report.Endpoints)
	}
	if hook := report.Endpoints[4]; hook.Kind != "webhook" || hook.Scheme != "https" || hook.Host != "hooks.example.com" || !hook.Enabled {
		t.Fatalf("webhook = %+v", hook)
	}
	if len(report.API.Tokens) != 2 || len(report.API.Operations) != 2 || report.API.Operations[0].OperationName != "CreateStream" || report.API.Operations[0].Requests != 20 {
		t.Fatalf("api = %+v", report.API)
	}
	if got := strings.Join(src.apiUsageAfter, ","); got != ",c1" {
		t.Fatalf("API usage cursors = %q", got)
	}
	if report.Usage.EgressGB != 0.5 || report.Usage.APIRequests != 42 || len(report.Artifacts) != 1 || report.Artifacts[0].CreatedSince != 1 || len(report.History) != 1 {
		t.Fatalf("usage=%+v artifacts=%+v history=%+v", report.Usage, report.Artifacts, report.History)
	}
	if report.Findings != nil {
		t.Fatalf("findings without --check: %+v", report.Findings)
	}
	for _, secret := range []string{"secret-path", "hook-secret", "token=", "cus_secret"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("report leaked %q", secret)
		}
	}
}

func TestTenantInspectRefusesWithoutAccessRecordOrSession(t *testing.T) {
	src := newFakeInspectSource()
	src.recordErr = errors.New("denied")
	var buf bytes.Buffer
	err := runTenantInspect(t.Context(), &buf, src, "jwt", inspectTenant, tenantInspectOptions{Since: time.Hour, Now: func() time.Time { return inspectNow }})
	if err == nil || len(src.calls) != 1 || buf.Len() != 0 {
		t.Fatalf("err=%v calls=%v output=%q, want a refusal before any read", err, src.calls, buf.String())
	}
	if err := runTenantInspect(t.Context(), &buf, newFakeInspectSource(), "", inspectTenant, tenantInspectOptions{Since: time.Hour}); err == nil || !strings.Contains(err.Error(), "platform-operator") {
		t.Fatalf("without a session: %v", err)
	}
}

func TestTenantInspectKeepsOtherSectionsWhenOneReadFails(t *testing.T) {
	src := newFakeInspectSource()
	src.billingErr = errors.New("purser down")
	report, _, err := runInspectJSON(t, src, true)
	if err == nil || !strings.Contains(err.Error(), "purser down") {
		t.Fatalf("err = %v, want the billing failure", err)
	}
	if len(report.Errors) != 1 || len(report.Streams) != 3 || len(report.Endpoints) != 5 || len(report.Findings) == 0 {
		t.Fatalf("errors=%v streams=%d endpoints=%d findings=%d", report.Errors, len(report.Streams), len(report.Endpoints), len(report.Findings))
	}
}

func TestTenantInspectCheckAddsFindingsWithoutDroppingData(t *testing.T) {
	plain, _, err := runInspectJSON(t, newFakeInspectSource(), false)
	if err != nil {
		t.Fatal(err)
	}
	checked, _, err := runInspectJSON(t, newFakeInspectSource(), true)
	if err != nil {
		t.Fatal(err)
	}
	plainJSON, _ := json.Marshal(plain)
	checked.Findings = nil
	checkedJSON, _ := json.Marshal(checked)
	if !bytes.Equal(plainJSON, checkedJSON) {
		t.Fatalf("--check changed collected data:\n%s\n%s", plainJSON, checkedJSON)
	}
	checked, _, _ = runInspectJSON(t, newFakeInspectSource(), true)
	rules := map[string]int{}
	for _, f := range checked.Findings {
		rules[f.Rule]++
	}
	want := map[string]int{"private-host": 1, "tunnel-host": 1, "non-network-scheme": 1, "unusual-protocol": 1, "burst-after-signup": 2, "many-ingest-sources": 2}
	for rule, n := range want {
		if rules[rule] != n {
			t.Errorf("rule %s fired %d times, want %d (findings %+v)", rule, rules[rule], n, checked.Findings)
		}
	}
}

func TestTenantInspectTextNamesEverySection(t *testing.T) {
	var buf bytes.Buffer
	if err := runTenantInspect(t.Context(), &buf, newFakeInspectSource(), "jwt", inspectTenant, tenantInspectOptions{Since: 7 * 24 * time.Hour, Check: true, Now: func() time.Time { return inspectNow }}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Tenant fresh-account", "signup=wallet", "balance=1234 EUR cents", "suspended=", "wallet ethereum:0xAbC",
		"live_a \"live_a\"", "state=live", "claim cluster=media-eu-1 node=edge-eu-1",
		"source=203.0.113.1", "reason=final downloaded=4096", "pull_source s-live_a rtsp://192.168.1.20:554",
		"mist_source s-live_c ts-exec:", "webhook wh-1 https://hooks.example.com", "api_token mutation CreateStream requests=20 errors=2",
		"bot-1 (t-1)", "egress_gb=0.500", "clip count=2", "tenant_suspended", "[tunnel-host]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret") {
		t.Fatalf("text output leaked a secret:\n%s", out)
	}
}

func TestInspectSignupMethod(t *testing.T) {
	at := func(d time.Duration) string { return inspectNow.Add(d).Format(time.RFC3339) }
	for name, tc := range map[string]struct {
		users []inspectUser
		want  string
	}{
		"no users":                {nil, "unknown"},
		"email only":              {[]inspectUser{{Email: "a@example.com", CreatedAt: at(0)}}, "email"},
		"wallet only":             {[]inspectUser{{CreatedAt: at(0), Wallets: []inspectWallet{{CreatedAt: at(0)}}}}, "wallet"},
		"wallet then email":       {[]inspectUser{{Email: "a@example.com", CreatedAt: at(0), Wallets: []inspectWallet{{CreatedAt: at(time.Minute)}}}}, "wallet"},
		"email then wallet later": {[]inspectUser{{Email: "a@example.com", CreatedAt: at(0), Wallets: []inspectWallet{{CreatedAt: at(48 * time.Hour)}}}}, "email"},
		"oldest user decides": {[]inspectUser{
			{Email: "invited@example.com", CreatedAt: at(time.Hour)},
			{CreatedAt: at(0), Wallets: []inspectWallet{{CreatedAt: at(0)}}},
		}, "wallet"},
		"no email and no wallet": {[]inspectUser{{CreatedAt: at(0)}}, "unknown"},
	} {
		if got := inspectSignupMethod(tc.users); got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}
