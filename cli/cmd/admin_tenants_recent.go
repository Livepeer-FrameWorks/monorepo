package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	periscopeclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// tenantRecentSource is every read `admin tenants list --since` makes.
type tenantRecentSource interface {
	ListTenants(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error)
	ListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error)
	TenantsActivity(ctx context.Context, tenantIDs []string, since, until time.Time) (*periscopepb.ListTenantActivityResponse, error)
	IngestSessions(ctx context.Context, req *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error)
}

type recentSignupRow struct {
	TenantID     string `json:"tenant_id"`
	Name         string `json:"name"`
	CreatedAt    string `json:"created_at"`
	Active       bool   `json:"active"`
	SignupMethod string `json:"signup_method"`
	Users        int    `json:"users"`
	Verified     bool   `json:"verified"` // At least one user verified an email.
	LastLoginAt  string `json:"last_login_at,omitempty"`
	// FirstIngestAt is the oldest ingest start since signup Periscope returned;
	// with FirstIngestTruncated it is only the oldest of the newest starts.
	FirstIngestAt        string  `json:"first_ingest_at,omitempty"`
	FirstIngestTruncated bool    `json:"first_ingest_truncated,omitempty"`
	IngestStarts         int     `json:"ingest_starts"`
	IngestHours          float64 `json:"ingest_hours"`
	ViewerHours          float64 `json:"viewer_hours"`
	APIRequests          int64   `json:"api_requests"`
}

type recentSignupsReport struct {
	Since   string            `json:"since"`
	Tenants []recentSignupRow `json:"tenants"`
	Errors  []string          `json:"errors,omitempty"`
}

// liveTenantRecentSource reuses the inspect source's Commodore and Periscope
// reads; it dials only Commodore, Quartermaster and Periscope.
type liveTenantRecentSource struct {
	*liveTenantInspectSource
}

func newLiveTenantRecentSource(ctx context.Context) (liveTenantRecentSource, string, func(), error) {
	cfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return liveTenantRecentSource{}, "", nil, err
	}
	if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
		return liveTenantRecentSource{}, "", nil, err
	}
	c, _, cCleanup, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return liveTenantRecentSource{}, "", nil, err
	}
	qm, _, qmCleanup, err := qmGRPCClientFromContext(ctx)
	if err != nil {
		_ = c.Close()
		cCleanup()
		return liveTenantRecentSource{}, "", nil, err
	}
	ps, _, psCleanup, err := periscopeGRPCClientFromContext(ctx)
	if err != nil {
		_ = qm.Close()
		qmCleanup()
		_ = c.Close()
		cCleanup()
		return liveTenantRecentSource{}, "", nil, err
	}
	cleanup := func() {
		_ = ps.Close()
		psCleanup()
		_ = qm.Close()
		qmCleanup()
		_ = c.Close()
		cCleanup()
	}
	return liveTenantRecentSource{&liveTenantInspectSource{commodore: c, quartermaster: qm, periscope: ps}}, cfg.Auth.JWT, cleanup, nil
}

func (s liveTenantRecentSource) ListTenants(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error) {
	return s.quartermaster.ListTenants(ctx, page)
}

func (s liveTenantRecentSource) TenantsActivity(ctx context.Context, tenantIDs []string, since, until time.Time) (*periscopepb.ListTenantActivityResponse, error) {
	return s.periscope.ListTenantActivity(ctx, &periscopeclient.TimeRangeOpts{StartTime: since, EndTime: until}, tenantIDs, int32(len(tenantIDs)))
}

// signupFromUsers names how an account signed up from its users' creation and
// wallet link times, whether any user verified an email, and the newest
// sign-in. It reads no emails into the result.
func signupFromUsers(users []*commodorepb.TenantUserEntry) (method string, verified bool, lastLogin string) {
	var collected []inspectUser
	for _, u := range users {
		user := inspectUser{Email: u.GetEmail(), CreatedAt: inspectTime(u.GetCreatedAt())}
		for _, wallet := range u.GetWallets() {
			user.Wallets = append(user.Wallets, inspectWallet{CreatedAt: inspectTime(wallet.GetCreatedAt())})
		}
		collected = append(collected, user)
		verified = verified || u.GetVerified()
		if login := inspectTime(u.GetLastLoginAt()); login > lastLogin {
			lastLogin = login
		}
	}
	return inspectSignupMethod(collected), verified, lastLogin
}

// runTenantsRecent lists tenants created within since, oldest first, with how
// they signed up and their activity since signup. A tenant whose details
// cannot be read is still listed; the command then exits non-zero.
func runTenantsRecent(ctx context.Context, w io.Writer, src tenantRecentSource, jwt string, since time.Duration, now time.Time, outputJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	from := now.Add(-since)
	report := &recentSignupsReport{Since: from.UTC().Format(time.RFC3339), Tenants: []recentSignupRow{}}
	fail := func(format string, args ...any) { report.Errors = append(report.Errors, fmt.Sprintf(format, args...)) }

	var recent []*quartermasterpb.Tenant
	err := collectPages(ctx, jwt, func(cctx context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, err := src.ListTenants(cctx, page)
		if err != nil {
			return nil, err
		}
		for _, t := range resp.GetTenants() {
			if t.GetCreatedAt() != nil && !t.GetCreatedAt().AsTime().Before(from) {
				recent = append(recent, t)
			}
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		return fmt.Errorf("list tenants: %w", err)
	}
	slices.SortFunc(recent, func(a, b *quartermasterpb.Tenant) int {
		return a.GetCreatedAt().AsTime().Compare(b.GetCreatedAt().AsTime())
	})

	ids := make([]string, 0, len(recent))
	for _, t := range recent {
		ids = append(ids, t.GetId())
	}
	activity := map[string]*periscopepb.TenantActivity{}
	if len(ids) > 0 {
		actx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, err := src.TenantsActivity(actx, ids, from, now)
		cancel()
		if err != nil {
			fail("read activity: %v", err)
		}
		for _, a := range resp.GetTenants() {
			activity[a.GetTenantId()] = a
		}
	}

	for _, t := range recent {
		row := recentSignupRow{TenantID: t.GetId(), Name: t.GetName(), CreatedAt: inspectTime(t.GetCreatedAt()), Active: t.GetIsActive()}
		cctx, cancel := adminRPCContext(ctx, jwt)
		users, err := src.ListTenantUsers(cctx, &commodorepb.AdminListTenantUsersRequest{TenantId: t.GetId(), Limit: operatorListPageSize})
		cancel()
		if err != nil {
			fail("%s users: %v", t.GetId(), err)
			row.SignupMethod = "unknown"
		} else {
			row.SignupMethod, row.Verified, row.LastLoginAt = signupFromUsers(users.GetUsers())
			row.Users = len(users.GetUsers())
		}
		ictx, icancel := context.WithTimeout(ctx, 30*time.Second)
		ingest, err := src.IngestSessions(ictx, &periscopepb.ListTenantIngestSessionsRequest{TenantId: t.GetId(), Since: t.GetCreatedAt(), Limit: 5000})
		icancel()
		if err != nil {
			fail("%s ingest: %v", t.GetId(), err)
		} else if starts := ingest.GetStarts(); len(starts) > 0 {
			row.IngestStarts = len(starts)
			row.FirstIngestAt = inspectTime(starts[len(starts)-1].GetStartedAt())
			row.FirstIngestTruncated = ingest.GetStartsTruncated()
		}
		if a := activity[t.GetId()]; a != nil {
			row.IngestHours, row.ViewerHours, row.APIRequests = a.GetIngestHours(), a.GetViewerHours(), a.GetApiRequests()
		}
		report.Tenants = append(report.Tenants, row)
	}

	if outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		ux.Heading(w, fmt.Sprintf("Tenants created since %s (%d)", report.Since, len(report.Tenants)))
		tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "TENANT\tNAME\tCREATED\tSIGNUP\tUSERS\tVERIFIED\tACTIVE\tFIRST INGEST\tSTARTS\tINGEST H\tVIEWER H\tAPI REQS")
		for _, row := range report.Tenants {
			first := dashIfEmpty(row.FirstIngestAt)
			if row.FirstIngestTruncated {
				first = "<=" + first
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%t\t%t\t%s\t%d\t%.1f\t%.1f\t%d\n", row.TenantID, ux.Text(row.Name), row.CreatedAt, row.SignupMethod,
				row.Users, row.Verified, row.Active, first, row.IngestStarts, row.IngestHours, row.ViewerHours, row.APIRequests)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, e := range report.Errors {
			_, _ = fmt.Fprintf(w, "incomplete: %s\n", e)
		}
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("recent signup listing incomplete: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}
