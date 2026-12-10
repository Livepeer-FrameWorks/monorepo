package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type fakeRecentSource struct {
	tenants     []*quartermasterpb.Tenant
	users       map[string][]*commodorepb.TenantUserEntry
	usersErr    map[string]error
	starts      map[string][]*periscopepb.TenantIngestStart
	truncated   map[string]bool
	activityIDs []string
}

func (f *fakeRecentSource) ListTenants(_ context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error) {
	// Two pages, to prove every page is read.
	if page.GetAfter() == "" {
		next := "p2"
		return &quartermasterpb.ListTenantsResponse{Tenants: f.tenants[:1], Pagination: &commonpb.CursorPaginationResponse{HasNextPage: true, EndCursor: &next}}, nil
	}
	return &quartermasterpb.ListTenantsResponse{Tenants: f.tenants[1:], Pagination: &commonpb.CursorPaginationResponse{}}, nil
}

func (f *fakeRecentSource) ListTenantUsers(_ context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	if err := f.usersErr[req.GetTenantId()]; err != nil {
		return nil, err
	}
	return &commodorepb.AdminListTenantUsersResponse{Users: f.users[req.GetTenantId()]}, nil
}

func (f *fakeRecentSource) TenantsActivity(_ context.Context, ids []string, _, _ time.Time) (*periscopepb.ListTenantActivityResponse, error) {
	f.activityIDs = ids
	return &periscopepb.ListTenantActivityResponse{Tenants: []*periscopepb.TenantActivity{{TenantId: "t-wallet", IngestHours: 2, ApiRequests: 99}}}, nil
}

func (f *fakeRecentSource) IngestSessions(_ context.Context, req *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error) {
	return &periscopepb.ListTenantIngestSessionsResponse{Starts: f.starts[req.GetTenantId()], StartsTruncated: f.truncated[req.GetTenantId()]}, nil
}

func TestTenantsRecentListsSignupsInWindowOldestFirst(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	src := &fakeRecentSource{
		tenants: []*quartermasterpb.Tenant{
			{Id: "t-email", Name: "email-co", IsActive: true, CreatedAt: inspectTS(*ts(-2 * time.Hour))},
			{Id: "t-old", Name: "old-co", IsActive: true, CreatedAt: inspectTS(*ts(-30 * 24 * time.Hour))},
			{Id: "t-wallet", Name: "wallet-co", IsActive: true, CreatedAt: inspectTS(*ts(-48 * time.Hour))},
		},
		users: map[string][]*commodorepb.TenantUserEntry{
			"t-email":  {{UserId: "u1", Email: "a@example.com", Verified: true, CreatedAt: inspectTS(*ts(-2 * time.Hour)), LastLoginAt: inspectTS(*ts(-time.Hour))}},
			"t-wallet": {{UserId: "u2", CreatedAt: inspectTS(*ts(-48 * time.Hour)), Wallets: []*commodorepb.TenantUserWallet{{ChainType: "ethereum", Address: "0x1", CreatedAt: inspectTS(*ts(-48 * time.Hour))}}}},
		},
		starts: map[string][]*periscopepb.TenantIngestStart{
			"t-wallet": {{StartedAt: inspectTS(*ts(-time.Hour))}, {StartedAt: inspectTS(*ts(-47 * time.Hour))}},
		},
		truncated: map[string]bool{"t-wallet": true},
	}
	var buf bytes.Buffer
	if err := runTenantsRecent(t.Context(), &buf, src, "jwt", 7*24*time.Hour, now, true); err != nil {
		t.Fatal(err)
	}
	report := &recentSignupsReport{}
	if err := json.Unmarshal(buf.Bytes(), report); err != nil {
		t.Fatal(err)
	}
	if len(report.Tenants) != 2 || report.Tenants[0].TenantID != "t-wallet" || report.Tenants[1].TenantID != "t-email" {
		t.Fatalf("tenants = %+v", report.Tenants)
	}
	if strings.Join(src.activityIDs, ",") != "t-wallet,t-email" {
		t.Fatalf("activity read for %v", src.activityIDs)
	}
	w := report.Tenants[0]
	if w.SignupMethod != "wallet" || w.Users != 1 || w.Verified || w.IngestStarts != 2 || w.FirstIngestAt != now.Add(-47*time.Hour).Format(time.RFC3339) ||
		!w.FirstIngestTruncated || w.IngestHours != 2 || w.APIRequests != 99 {
		t.Fatalf("wallet row = %+v", w)
	}
	e := report.Tenants[1]
	if e.SignupMethod != "email" || !e.Verified || e.LastLoginAt != now.Add(-time.Hour).Format(time.RFC3339) || e.FirstIngestAt != "" || e.IngestStarts != 0 {
		t.Fatalf("email row = %+v", e)
	}

	buf.Reset()
	if err := runTenantsRecent(t.Context(), &buf, src, "jwt", 7*24*time.Hour, now, false); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, "wallet-co") || !strings.Contains(out, "<="+now.Add(-47*time.Hour).Format(time.RFC3339)) || strings.Contains(out, "old-co") {
		t.Fatalf("text output:\n%s", out)
	}
}

func TestTenantsRecentListsTenantWhoseUsersCannotBeRead(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	src := &fakeRecentSource{
		tenants:  []*quartermasterpb.Tenant{{Id: "t-a", Name: "a", CreatedAt: inspectTS(now.Add(-time.Hour))}, {Id: "t-b", Name: "b", CreatedAt: inspectTS(now.Add(-time.Hour))}},
		usersErr: map[string]error{"t-a": errors.New("commodore down")},
	}
	var buf bytes.Buffer
	err := runTenantsRecent(t.Context(), &buf, src, "jwt", 24*time.Hour, now, true)
	if err == nil || !strings.Contains(err.Error(), "commodore down") {
		t.Fatalf("err = %v", err)
	}
	report := &recentSignupsReport{}
	if decodeErr := json.Unmarshal(buf.Bytes(), report); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if len(report.Tenants) != 2 || report.Tenants[0].SignupMethod != "unknown" || len(report.Errors) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if err := runTenantsRecent(t.Context(), &buf, src, "", time.Hour, now, true); err == nil || !strings.Contains(err.Error(), "platform-operator") {
		t.Fatalf("without a session: %v", err)
	}
}
