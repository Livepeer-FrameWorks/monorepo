package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	toolTenant = "5eed0015-0000-4000-8000-000000000001"
	toolOtherA = "5eed0015-0000-4000-8000-00000000000a"
	toolOtherB = "5eed0015-0000-4000-8000-00000000000b"
)

// operatorToolsFake answers every read the operator tools make and records what
// it was asked.
type operatorToolsFake struct {
	calls         []string
	accountFacts  *commonpb.ListSharedTenantFactsResponse
	addressFacts  *commonpb.ListSharedTenantFactsResponse
	addressErr    error
	auditErr      error
	watched       *commodorepb.AdminListWatchedTenantsResponse
	activityErrOn string
	matching      int
	networks      *periscopepb.PreviewSignupNetworksResponse
	paidErr       error
	paidAsked     int
	pauses        *commodorepb.AdminSignupPausesResponse
}

func (f *operatorToolsFake) call(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *operatorToolsFake) AdminRecordDiagnosticRead(_ context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
	f.call("audit %s %s", req.GetKind(), req.GetTargetId())
	return f.auditErr
}

func (f *operatorToolsFake) AdminListSharedAccountFacts(_ context.Context, req *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error) {
	f.call("accounts %s", strings.Join(req.GetKinds(), ","))
	return f.accountFacts, nil
}

func (f *operatorToolsFake) ListSharedAddressFacts(_ context.Context, req *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error) {
	f.call("addresses %s", strings.Join(req.GetKinds(), ","))
	return f.addressFacts, f.addressErr
}

func (f *operatorToolsFake) AdminWatchTenant(_ context.Context, req *commodorepb.AdminWatchTenantRequest) (*commodorepb.AdminWatchTenantResponse, error) {
	f.call("watch %s", req.GetTenantId())
	return &commodorepb.AdminWatchTenantResponse{Created: true, Watch: &commodorepb.WatchedTenant{TenantId: req.GetTenantId(), ExpiresAt: req.GetExpiresAt()}}, nil
}

func (f *operatorToolsFake) AdminListWatchedTenants(context.Context, *commodorepb.AdminListWatchedTenantsRequest) (*commodorepb.AdminListWatchedTenantsResponse, error) {
	f.call("watched")
	return f.watched, nil
}

func (f *operatorToolsFake) AdminUnwatchTenant(_ context.Context, req *commodorepb.AdminUnwatchTenantRequest) (*commodorepb.AdminUnwatchTenantResponse, error) {
	f.call("unwatch %s", req.GetTenantId())
	return &commodorepb.AdminUnwatchTenantResponse{Watch: &commodorepb.WatchedTenant{TenantId: req.GetTenantId()}}, nil
}

func (f *operatorToolsFake) TenantsActivity(_ context.Context, ids []string, since, _ time.Time) (*periscopepb.ListTenantActivityResponse, error) {
	f.call("activity %s %s", since.Format(time.RFC3339), strings.Join(ids, ","))
	if f.activityErrOn != "" && slices.Contains(ids, f.activityErrOn) {
		return nil, errors.New("clickhouse unavailable")
	}
	return &periscopepb.ListTenantActivityResponse{Tenants: []*periscopepb.TenantActivity{{TenantId: ids[0], IngestHours: 2.5, ApiRequests: 12}}}, nil
}

func (f *operatorToolsFake) AdminPreviewAccountBlock(_ context.Context, req *commodorepb.AdminPreviewAccountBlockRequest) (*commodorepb.AdminPreviewAccountBlockResponse, error) {
	from := 0
	if req.GetAfterTenantId() != "" {
		if _, err := fmt.Sscanf(req.GetAfterTenantId(), "tenant-%d", &from); err != nil {
			return nil, err
		}
	}
	response := &commodorepb.AdminPreviewAccountBlockResponse{Value: req.GetValue(), TenantCount: int64(f.matching)}
	for i := from + 1; i <= min(f.matching, from+int(req.GetLimit())); i++ {
		response.TenantIds = append(response.TenantIds, fmt.Sprintf("tenant-%06d", i))
	}
	response.HasMore = from+len(response.TenantIds) < f.matching
	return response, nil
}

func (f *operatorToolsFake) PreviewSignupNetworks(_ context.Context, req *periscopepb.PreviewSignupNetworksRequest) (*periscopepb.PreviewSignupNetworksResponse, error) {
	f.call("networks %s", strings.Join(req.GetNetworks(), ","))
	return f.networks, nil
}

func (f *operatorToolsFake) AdminListPaidTenants(_ context.Context, req *purserpb.AdminListPaidTenantsRequest) (*purserpb.AdminListPaidTenantsResponse, error) {
	if len(req.GetTenantIds()) == 0 || len(req.GetTenantIds()) > 1000 {
		return nil, fmt.Errorf("asked for %d tenants", len(req.GetTenantIds()))
	}
	f.paidAsked += len(req.GetTenantIds())
	return &purserpb.AdminListPaidTenantsResponse{PaidTenantIds: req.GetTenantIds()[:1]}, f.paidErr
}

func (f *operatorToolsFake) AdminPauseSignups(_ context.Context, req *commodorepb.AdminPauseSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	f.call("pause %s", strings.Join(req.GetMethods(), ","))
	return f.pauses, nil
}

func (f *operatorToolsFake) AdminListSignupPauses(context.Context, *commodorepb.AdminListSignupPausesRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	f.call("pauses")
	return f.pauses, nil
}

func (f *operatorToolsFake) AdminResumeSignups(_ context.Context, req *commodorepb.AdminResumeSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error) {
	f.call("resume %s", strings.Join(req.GetMethods(), ","))
	return f.pauses, nil
}

// Without a stored user session no command reaches a service.
func TestOperatorToolsNeedAnOperatorSession(t *testing.T) {
	ctx := t.Context()
	f := &operatorToolsFake{}
	var out bytes.Buffer
	for name, run := range map[string]func() error{
		"related": func() error {
			return runTenantsRelated(ctx, &out, f, f, "", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant}, false)
		},
		"watch": func() error {
			return runTenantWatch(ctx, &out, f, "", &commodorepb.AdminWatchTenantRequest{TenantId: toolTenant}, false)
		},
		"watched": func() error {
			return runTenantsWatched(ctx, &out, f, f, "", &commodorepb.AdminListWatchedTenantsRequest{}, time.Now(), false)
		},
		"unwatch": func() error {
			return runTenantUnwatch(ctx, &out, f, "", &commodorepb.AdminUnwatchTenantRequest{TenantId: toolTenant}, false)
		},
		"preview": func() error { return runAccountBlockPreview(ctx, &out, f, f, "", "email_domain", "example.com", false) },
		"network preview": func() error {
			return runNetworkPreview(ctx, &out, f, f, "", "signup_list", "", []string{"192.0.2.0/24"}, false)
		},
		"pause":  func() error { return runSignupPause(ctx, &out, f, "", &commodorepb.AdminPauseSignupsRequest{}, false) },
		"status": func() error { return runSignupStatus(ctx, &out, f, "", false) },
		"resume": func() error {
			return runSignupResume(ctx, &out, f, "", &commodorepb.AdminResumeSignupsRequest{}, false)
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "platform-operator session") {
			t.Errorf("%s without a session = %v", name, err)
		}
	}
	if len(f.calls) != 0 || out.Len() != 0 {
		t.Errorf("calls = %v, output = %q; want none", f.calls, out.String())
	}
}

func TestRelatedTenantsRankTheRarestFactFirst(t *testing.T) {
	f := &operatorToolsFake{
		accountFacts: &commonpb.ListSharedTenantFactsResponse{UnreadableValues: 1, Facts: []*commonpb.SharedTenantFact{
			{Kind: "email_domain", Value: "example.com", OtherTenants: 4100, TenantIds: []string{toolOtherA}, TenantIdsTruncated: true},
			{Kind: "wallet", Value: "0xabc", OtherTenants: 1, TenantIds: []string{toolOtherB}},
		}},
		addressFacts: &commonpb.ListSharedTenantFactsResponse{Facts: []*commonpb.SharedTenantFact{
			{Kind: "signup_network", Value: "192.0.2.0/24", OtherTenants: 2, TenantIds: []string{toolOtherA, toolOtherB}},
		}},
	}
	var out bytes.Buffer
	if err := runTenantsRelated(t.Context(), &out, f, f, "jwt", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant, Limit: 1}, true); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "audit tenant-related "+toolTenant {
		t.Fatalf("calls = %v, want the audit first", f.calls)
	}
	var report relatedTenantsReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, fact := range report.Facts {
		kinds = append(kinds, fact.Kind)
	}
	if !slices.Equal(kinds, []string{"wallet", "signup_network", "email_domain"}) || !report.Truncated {
		t.Errorf("facts = %v truncated=%t", kinds, report.Truncated)
	}
	if len(report.Tenants) != 2 || report.Tenants[0].TenantID != toolOtherB || !slices.Equal(report.Tenants[0].Shared, []string{"wallet 0xabc", "signup_network 192.0.2.0/24"}) {
		t.Errorf("tenants = %+v", report.Tenants)
	}
	out.Reset()
	if err := runTenantsRelated(t.Context(), &out, f, f, "jwt", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant, Limit: 1}, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"4100", "1 (truncated)", "--kind email_domain --value example.com --after " + toolOtherA, "1 restream destinations could not be read"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestRelatedTenantsPartialReadFailsAfterPrinting(t *testing.T) {
	f := &operatorToolsFake{addressErr: errors.New("clickhouse unavailable"), accountFacts: &commonpb.ListSharedTenantFactsResponse{
		Facts: []*commonpb.SharedTenantFact{{Kind: "wallet", Value: "0xabc", OtherTenants: 1, TenantIds: []string{toolOtherB}}},
	}}
	var out bytes.Buffer
	err := runTenantsRelated(t.Context(), &out, f, f, "jwt", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant}, false)
	if err == nil || !strings.Contains(err.Error(), "clickhouse unavailable") || !strings.Contains(out.String(), "0xabc") || !strings.Contains(out.String(), "incomplete: periscope") {
		t.Fatalf("err = %v, output:\n%s", err, out.String())
	}
	// A read that could not be audited returns nothing.
	f, out = &operatorToolsFake{auditErr: errors.New("refused")}, bytes.Buffer{}
	if err := runTenantsRelated(t.Context(), &out, f, f, "jwt", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant}, false); err == nil || len(f.calls) != 1 || out.Len() != 0 {
		t.Fatalf("unaudited read = %v, calls %v, output %q", err, f.calls, out.String())
	}
}

func TestRelatedRequestAsksOnlyTheOwnerOfAKindAndRefusesBadFlags(t *testing.T) {
	f := &operatorToolsFake{accountFacts: &commonpb.ListSharedTenantFactsResponse{}}
	if err := runTenantsRelated(t.Context(), &bytes.Buffer{}, f, f, "jwt", &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant, Kinds: []string{"wallet"}}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls[1:], []string{"accounts wallet"}) {
		t.Errorf("calls = %v", f.calls)
	}
	for name, change := range map[string]func(*commonpb.ListSharedTenantFactsRequest) string{
		"tenant":               func(r *commonpb.ListSharedTenantFactsRequest) string { r.TenantId = "x"; return "" },
		"kind":                 func(r *commonpb.ListSharedTenantFactsRequest) string { r.Kinds = []string{"name"}; return "" },
		"value without kind":   func(r *commonpb.ListSharedTenantFactsRequest) string { r.Value = "x"; return "" },
		"after without a fact": func(r *commonpb.ListSharedTenantFactsRequest) string { r.AfterTenantId = toolOtherA; return "" },
		"limit":                func(r *commonpb.ListSharedTenantFactsRequest) string { r.Limit = 501; return "" },
		"since":                func(*commonpb.ListSharedTenantFactsRequest) string { return "91d" },
	} {
		request := &commonpb.ListSharedTenantFactsRequest{TenantId: toolTenant, Limit: 20}
		if err := prepareRelatedRequest(request, change(request), time.Now()); err == nil {
			t.Errorf("bad %s accepted", name)
		}
	}
}

func TestWatchedTenantsShowActivitySinceTheDayTheyWereAdded(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	watch := func(id string, added, expires time.Time) *commodorepb.WatchedTenant {
		return &commodorepb.WatchedTenant{TenantId: id, Reason: "review", AddedBy: "op", AddedAt: timestamppb.New(added), ExpiresAt: timestamppb.New(expires)}
	}
	f := &operatorToolsFake{activityErrOn: toolOtherB, watched: &commodorepb.AdminListWatchedTenantsResponse{HasMore: true, Tenants: []*commodorepb.WatchedTenant{
		watch(toolTenant, now.Add(-24*time.Hour), now.Add(time.Hour)), watch(toolOtherA, now.Add(-26*time.Hour), now.Add(-time.Hour)), watch(toolOtherB, now, now.Add(time.Hour)),
	}}}
	var out bytes.Buffer
	err := runTenantsWatched(t.Context(), &out, f, f, "jwt", &commodorepb.AdminListWatchedTenantsRequest{}, now, true)
	if err == nil || !strings.Contains(err.Error(), "clickhouse unavailable") {
		t.Fatalf("err = %v, want the failed activity read", err)
	}
	if !slices.Equal(f.calls, []string{"watched", "activity 2026-01-09T00:00:00Z " + toolTenant + "," + toolOtherA, "activity 2026-01-10T00:00:00Z " + toolOtherB}) {
		t.Errorf("calls = %q", f.calls)
	}
	var report watchedTenantsReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Tenants) != 3 || !report.Truncated || report.NextAfter != toolOtherB {
		t.Fatalf("report = %+v", report)
	}
	if a := report.Tenants[0].Activity; a == nil || a.IngestHours != 2.5 || a.APIRequests != 12 {
		t.Errorf("activity = %+v", a)
	}
	// A quiet tenant has zero activity; an unread one has none.
	if a := report.Tenants[1].Activity; a == nil || a.APIRequests != 0 || !report.Tenants[1].Expired {
		t.Errorf("quiet tenant = %+v", report.Tenants[1])
	}
	if report.Tenants[2].Activity != nil {
		t.Errorf("unread activity = %+v, want null", report.Tenants[2].Activity)
	}
}

func TestBlockPreviewCountsPaymentsAcrossPagesAndMarksTheBound(t *testing.T) {
	for _, tc := range []struct {
		matching, asked, paid int
		truncated             bool
	}{{0, 0, 0, false}, {1500, 1500, 2, false}, {6100, 5000, 5, true}} {
		f := &operatorToolsFake{matching: tc.matching}
		var out bytes.Buffer
		if err := runAccountBlockPreview(t.Context(), &out, f, f, "jwt", "email_domain", "example.com", true); err != nil {
			t.Fatal(err)
		}
		var report blockPreviewReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		m := report.Matches
		if m.Tenants != int64(tc.matching) || f.paidAsked != tc.asked || m.PaidTenants != tc.paid || m.Truncated != tc.truncated {
			t.Errorf("%d matching: asked %d, matches = %d tenants, %d paid, truncated=%t", tc.matching, f.paidAsked, m.Tenants, m.PaidTenants, m.Truncated)
		}
	}
	f := &operatorToolsFake{matching: 3, paidErr: errors.New("purser unavailable")}
	var out bytes.Buffer
	if err := runAccountBlockPreview(t.Context(), &out, f, f, "jwt", "email_domain", "example.com", false); err == nil || out.Len() != 0 {
		t.Errorf("unread payments = %v, output %q; want an error instead of zero paid", err, out.String())
	}
}

func TestNetworkPreviewSeparatesPossibleMatches(t *testing.T) {
	f := &operatorToolsFake{networks: &periscopepb.PreviewSignupNetworksResponse{
		CoveredTenants: 1, CoveredTenantIds: []string{toolOtherA}, PossibleTenants: 7, PossibleTenantIds: []string{toolOtherB}, TenantIdsTruncated: true, RecordedTenants: 40,
	}}
	var out bytes.Buffer
	if err := runNetworkPreview(t.Context(), &out, f, f, "jwt", "signup_list", "", []string{"192.0.2.9/32", "198.51.100.0/24"}, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 networks", "Match: 1 tenants, 1 ever paid", "May match: 7 tenants, at least 1 ever paid (truncated", "of 40 tenants", "Nothing was changed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestBlockPreviewValueRefusesTypesWithoutAccounts(t *testing.T) {
	if parsed, value, err := blockPreviewValue("email_domain", " Example.com "); err != nil || parsed != blocklist.EmailDomain || value != "example.com" {
		t.Errorf("email_domain = %v %q %v", parsed, value, err)
	}
	if _, _, err := blockPreviewValue("target_host", "relay.example"); err == nil || !strings.Contains(err.Error(), "do not match accounts") {
		t.Errorf("target_host = %v", err)
	}
}

func TestSignupPauseRequestNeedsMethodReasonAndShortExpiry(t *testing.T) {
	now := time.Now()
	request, err := signupPauseRequest("both", "wave", "2h", now)
	if err != nil || !slices.Equal(request.GetMethods(), []string{"wallet", "email"}) || !request.GetExpiresAt().AsTime().Equal(now.Add(2*time.Hour)) {
		t.Fatalf("request = %+v, %v", request, err)
	}
	for name, tc := range map[string][3]string{
		"method": {"", "wave", "2h"}, "unknown method": {"all", "wave", "2h"}, "reason": {"wallet", " ", "2h"},
		"expiry": {"wallet", "wave", ""}, "long expiry": {"wallet", "wave", "25h"}, "negative expiry": {"wallet", "wave", "-1h"},
	} {
		if _, err := signupPauseRequest(tc[0], tc[1], tc[2], now); err == nil {
			t.Errorf("bad %s accepted", name)
		}
	}
}

func TestSignupPauseOutput(t *testing.T) {
	f := &operatorToolsFake{pauses: &commodorepb.AdminSignupPausesResponse{Pauses: []*commodorepb.SignupPause{{Method: "email", Reason: "wave", PausedBy: "op", ExpiresAt: timestamppb.Now()}}}}
	var out bytes.Buffer
	if err := runSignupResume(t.Context(), &out, f, "jwt", &commodorepb.AdminResumeSignupsRequest{Methods: []string{"wallet"}}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Nothing to resume") || !strings.Contains(out.String(), "email") {
		t.Errorf("resume of an open method = %q, want the remaining pause shown", out.String())
	}
	f.pauses = &commodorepb.AdminSignupPausesResponse{}
	out.Reset()
	if err := runSignupStatus(t.Context(), &out, f, "jwt", false); err != nil || !strings.Contains(out.String(), "No sign-up method is paused") {
		t.Errorf("status = %q, %v", out.String(), err)
	}
}
