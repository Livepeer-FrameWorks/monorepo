package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"

	bosunclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/bosun"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	periscopeclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// inspectAPIUsageMaxPages bounds the 5-minute API usage windows one
	// inspection reads (pages of operatorListPageSize).
	inspectAPIUsageMaxPages = 20
	// inspectWalletSignupWindow is how close to its user's creation a wallet
	// must be linked for the account to count as a wallet signup.
	inspectWalletSignupWindow = 5 * time.Minute
)

// tenantInspectSource is every read `admin tenants inspect` makes. Each one is
// an existing read-only operator RPC of the service that owns the data.
type tenantInspectSource interface {
	RecordInspectRead(ctx context.Context, tenantID string) error
	GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error)
	ListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error)
	ListAccountHistory(ctx context.Context, req *commodorepb.AdminListAccountHistoryRequest) (*commodorepb.AdminListAccountHistoryResponse, error)
	DiagnoseBilling(ctx context.Context, tenantID string) (*purserpb.DiagnoseBillingResponse, error)
	ListTenantStreams(ctx context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error)
	GetTenantInventory(ctx context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error)
	ListAPITokens(ctx context.Context, tenantID string, page *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error)
	DiagnoseWebhooks(ctx context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error)
	// The Periscope reads authenticate with the manifest service token; the
	// tenant-scoped ones refuse a user JWT whose tenant is not the target.
	StreamsStatus(ctx context.Context, tenantID string, streamIDs []string) (*periscopepb.StreamsStatusResponse, error)
	IngestSessions(ctx context.Context, req *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error)
	TenantActivity(ctx context.Context, tenantID string, since, until time.Time) (*periscopepb.ListTenantActivityResponse, error)
	APIUsage(ctx context.Context, tenantID string, since, until time.Time, after *string) (*periscopepb.GetAPIUsageResponse, error)
	// ContainmentServices reads what 'admin tenants contain' would act on.
	ContainmentServices() containmentServices
}

type tenantInspectOptions struct {
	Since time.Duration
	Check bool
	JSON  bool
	Now   func() time.Time
}

type inspectWallet struct {
	Chain      string `json:"chain"`
	Address    string `json:"address"`
	CreatedAt  string `json:"created_at,omitempty"`
	LastAuthAt string `json:"last_auth_at,omitempty"`
}

type inspectUser struct {
	UserID           string          `json:"user_id"`
	Email            string          `json:"email,omitempty"`
	Role             string          `json:"role"`
	Active           bool            `json:"active"`
	Verified         bool            `json:"verified"`
	PlatformOperator bool            `json:"platform_operator,omitempty"`
	CreatedAt        string          `json:"created_at,omitempty"`
	LastLoginAt      string          `json:"last_login_at,omitempty"`
	Wallets          []inspectWallet `json:"wallets"`
}

type inspectBalance struct {
	Cents    int64  `json:"cents"`
	Currency string `json:"currency"`
}

type inspectAccount struct {
	Name               string           `json:"name"`
	CreatedAt          string           `json:"created_at,omitempty"`
	Active             bool             `json:"active"`
	DeploymentTier     string           `json:"deployment_tier,omitempty"`
	SignupMethod       string           `json:"signup_method"` // email, wallet or unknown.
	Users              []inspectUser    `json:"users"`
	UsersTruncated     bool             `json:"users_truncated,omitempty"`
	SubscriptionStatus string           `json:"subscription_status,omitempty"`
	BillingTier        string           `json:"billing_tier,omitempty"`
	BillingModel       string           `json:"billing_model,omitempty"`
	Balances           []inspectBalance `json:"balances"`
	SuspendedAt        string           `json:"suspended_at,omitempty"`
	SuspendedBy        string           `json:"suspended_by,omitempty"`
	SuspensionSync     string           `json:"suspension_sync,omitempty"`
	ClosedAt           string           `json:"closed_at,omitempty"`
	ClosureSync        string           `json:"closure_sync,omitempty"`
}

type inspectStream struct {
	StreamID         string `json:"stream_id"`
	InternalName     string `json:"internal_name"`
	Title            string `json:"title"`
	CreatedAt        string `json:"created_at,omitempty"`
	IngestMode       string `json:"ingest_mode"`
	RecordingEnabled bool   `json:"recording_enabled"`
	DVRChapterMode   string `json:"dvr_chapter_mode,omitempty"`
	AlwaysOn         bool   `json:"always_on"`
	Status           string `json:"status,omitempty"` // Periscope's live state; empty when it holds none.
	LastStartedAt    string `json:"last_started_at,omitempty"`
	LastEndedAt      string `json:"last_ended_at,omitempty"`
	ClaimClusterID   string `json:"claim_cluster_id,omitempty"`
	ClaimNodeID      string `json:"claim_node_id,omitempty"`
	ClaimRenewedAt   string `json:"claim_renewed_at,omitempty"`
	LastClusterID    string `json:"last_cluster_id,omitempty"`
}

type inspectIngestStart struct {
	StartedAt     string `json:"started_at"`
	StreamID      string `json:"stream_id"`
	StreamName    string `json:"stream_name"`
	NodeID        string `json:"node_id"`
	ClusterID     string `json:"cluster_id,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
	SourceAddress string `json:"source_address,omitempty"`
	CountryCode   string `json:"country_code,omitempty"`
	City          string `json:"city,omitempty"`
}

type inspectIngestEnd struct {
	StreamID        string `json:"stream_id"`
	StreamName      string `json:"stream_name"`
	NodeID          string `json:"node_id"`
	ClusterID       string `json:"cluster_id,omitempty"`
	StartedAt       string `json:"started_at"`
	EndedAt         string `json:"ended_at"`
	ClosedReason    string `json:"closed_reason,omitempty"`
	DownloadedBytes int64  `json:"downloaded_bytes"`
	UploadedBytes   int64  `json:"uploaded_bytes"`
}

type inspectIngest struct {
	Starts          []inspectIngestStart `json:"starts"`
	StartsTruncated bool                 `json:"starts_truncated,omitempty"`
	Ends            []inspectIngestEnd   `json:"ends"`
	EndsTruncated   bool                 `json:"ends_truncated,omitempty"`
}

// inspectEndpoint is one tenant-supplied URL as scheme and host only.
type inspectEndpoint struct {
	Kind       string `json:"kind"` // pull_source, mist_source, push_target or webhook.
	ID         string `json:"id"`
	StreamID   string `json:"stream_id,omitempty"`
	Scheme     string `json:"scheme"`
	Host       string `json:"host"`
	Enabled    bool   `json:"enabled"`
	Status     string `json:"status,omitempty"`
	Platform   string `json:"platform,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	Unreadable string `json:"unreadable,omitempty"`
}

type inspectAPIOperation struct {
	AuthType      string `json:"auth_type"`
	OperationType string `json:"operation_type"`
	OperationName string `json:"operation_name"`
	Requests      uint64 `json:"requests"`
	Errors        uint64 `json:"errors"`
}

type inspectAPIToken struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Permissions []string `json:"permissions"`
	CreatedAt   string   `json:"created_at,omitempty"`
	LastUsedAt  string   `json:"last_used_at,omitempty"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
}

type inspectAPI struct {
	Operations          []inspectAPIOperation `json:"operations"`
	OperationsTruncated bool                  `json:"operations_truncated,omitempty"`
	Tokens              []inspectAPIToken     `json:"tokens"`
}

type inspectUsage struct {
	IngestHours    float64 `json:"ingest_hours"`
	ViewerHours    float64 `json:"viewer_hours"`
	EgressGB       float64 `json:"egress_gb"`
	UniqueViewers  int64   `json:"unique_viewers"`
	ViewerSessions int64   `json:"viewer_sessions"`
	APIRequests    int64   `json:"api_requests"`
	APIErrors      int64   `json:"api_errors"`
	LiveStreams    int32   `json:"live_streams"`
	CurrentViewers int32   `json:"current_viewers"`
}

type inspectArtifacts struct {
	Kind         string `json:"kind"`
	Count        int64  `json:"count"`
	SizeBytes    int64  `json:"size_bytes"`
	CreatedSince int64  `json:"created_in_window"`
}

type inspectHistoryEntry struct {
	At       string `json:"at"`
	Action   string `json:"action"`
	TargetID string `json:"target_id"`
	ActorID  string `json:"actor_user_id"`
	Reason   string `json:"reason"`
}

type tenantInspectReport struct {
	TenantID           string                `json:"tenant_id"`
	Since              string                `json:"since"`
	Until              string                `json:"until"`
	Account            inspectAccount        `json:"account"`
	Streams            []inspectStream       `json:"streams"`
	Ingest             inspectIngest         `json:"ingest"`
	Endpoints          []inspectEndpoint     `json:"endpoints"`
	EndpointsTruncated bool                  `json:"endpoints_truncated,omitempty"`
	API                inspectAPI            `json:"api"`
	Usage              inspectUsage          `json:"usage"`
	Artifacts          []inspectArtifacts    `json:"artifacts"`
	History            []inspectHistoryEntry `json:"history"`
	HistoryHasMore     bool                  `json:"history_has_more,omitempty"`
	Containment        *containmentInventory `json:"containment"`
	Findings           []inspectFinding      `json:"findings,omitempty"`
	Errors             []string              `json:"errors,omitempty"`
}

func newAdminTenantsInspectCmd() *cobra.Command {
	var since string
	opts := tenantInspectOptions{}
	cmd := &cobra.Command{
		Use:   "inspect <tenant-id>",
		Short: "Collect what a tenant account is doing: account, streams, ingest, endpoints, API use",
		Long: `Collect one tenant's raw activity signals for a platform operator: the account
(creation, signup method, users and wallets, verification, billing, suspension
and closure), every stream with its recording settings and live state, ingest
starts with the publisher address and GeoIP the edge reported, ended ingest
sessions, stream sources, push targets and webhooks as scheme and host only,
API usage by operation and API token metadata, viewer and egress totals,
clip/DVR/VOD totals, the private operator history, and what the tenant can still
use: the inventory 'frameworks admin tenants contain' acts on.

--check adds findings from a fixed rule table: URLs on private, loopback,
link-local or tunnel hosts, IPTV panel or restream relay hosts, non-network
source schemes, unusual protocols,
streams or API tokens created right after signup, and ingest from many
addresses. Rules only add findings; they never remove collected data.

Needs a platform-operator login. The access is appended to the operator
account's private history before anything is read. Nothing is changed. Stream
keys, token values, URL paths, query strings and credentials are never printed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := uuid.Parse(strings.TrimSpace(args[0]))
			if err != nil {
				return fmt.Errorf("expected a tenant UUID, got %q", args[0])
			}
			normalized, err := normalizeDuration(since)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			if opts.Since, err = time.ParseDuration(normalized); err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			src, jwt, cleanup, err := newLiveTenantInspectSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			opts.JSON = output == "json"
			return runTenantInspect(cmd.Context(), cmd.OutOrStdout(), src, jwt, id.String(), opts)
		},
	}
	cmd.Flags().StringVar(&since, "since", "7d", "activity window (e.g. 24h, 7d, 30d)")
	cmd.Flags().BoolVar(&opts.Check, "check", false, "add findings from the suspicious-signal rule table")
	return cmd
}

// liveTenantInspectSource reads through the owning services' gRPC clients.
type liveTenantInspectSource struct {
	commodore     *commodore.GRPCClient
	quartermaster *qmclient.GRPCClient
	purser        *purserclient.GRPCClient
	periscope     *periscopeclient.GRPCClient
	bosun         *bosunclient.GRPCClient
}

func newLiveTenantInspectSource(ctx context.Context) (*liveTenantInspectSource, string, func(), error) {
	var cleanups []func()
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	fail := func(err error) (*liveTenantInspectSource, string, func(), error) {
		cleanup()
		return nil, "", nil, err
	}
	cfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return fail(err)
	}
	if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
		return fail(err)
	}
	src := &liveTenantInspectSource{}
	c, _, cCleanup, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, cCleanup, func() { _ = c.Close() })
	src.commodore = c
	qm, _, qmCleanup, err := qmGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, qmCleanup, func() { _ = qm.Close() })
	src.quartermaster = qm
	p, _, pCleanup, err := purserGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, pCleanup, func() { _ = p.Close() })
	src.purser = p
	ps, _, psCleanup, err := periscopeGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, psCleanup, func() { _ = ps.Close() })
	src.periscope = ps
	b, bCleanup, err := bosunGRPCClientFromContext(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, bCleanup)
	src.bosun = b
	return src, cfg.Auth.JWT, cleanup, nil
}

// bosunGRPCClientFromContext dials Bosun for the active context. The returned
// cleanup closes the client and releases the endpoint.
func bosunGRPCClientFromContext(ctx context.Context, cfg fwcfg.Context) (*bosunclient.GRPCClient, func(), error) {
	ep, err := controlplane.ResolveGRPC(ctx, cfg, "bosun")
	if err != nil {
		return nil, nil, err
	}
	b, err := bosunclient.NewGRPCClient(bosunclient.GRPCConfig{GRPCAddr: ep.Address, Timeout: 30 * time.Second, Logger: logging.NewLogger(), ServiceToken: cfg.Auth.ServiceToken, AllowInsecure: ep.AllowInsecure, CACertFile: ep.CACertFile, CACertPEM: ep.CACertPEM, ServerName: ep.ServerName})
	if err != nil {
		ep.Cleanup()
		return nil, nil, fmt.Errorf("failed to connect to Bosun gRPC: %w", err)
	}
	return b, func() { _ = b.Close(); ep.Cleanup() }, nil
}

func (s *liveTenantInspectSource) RecordInspectRead(ctx context.Context, tenantID string) error {
	if err := s.commodore.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-inspect", TargetId: tenantID}); err != nil {
		return diagnosticAccessError("tenant-inspect", err)
	}
	return nil
}

func (s *liveTenantInspectSource) GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error) {
	return s.quartermaster.GetTenant(ctx, tenantID)
}

func (s *liveTenantInspectSource) ListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	return s.commodore.AdminListTenantUsers(ctx, req)
}

func (s *liveTenantInspectSource) ListAccountHistory(ctx context.Context, req *commodorepb.AdminListAccountHistoryRequest) (*commodorepb.AdminListAccountHistoryResponse, error) {
	return s.commodore.AdminListAccountHistory(ctx, req)
}

func (s *liveTenantInspectSource) DiagnoseBilling(ctx context.Context, tenantID string) (*purserpb.DiagnoseBillingResponse, error) {
	return s.purser.DiagnoseBilling(ctx, tenantID)
}

func (s *liveTenantInspectSource) ListTenantStreams(ctx context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	return s.commodore.AdminListTenantStreams(ctx, req)
}

func (s *liveTenantInspectSource) GetTenantInventory(ctx context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error) {
	return s.commodore.AdminGetTenantInventory(ctx, req)
}

func (s *liveTenantInspectSource) ListAPITokens(ctx context.Context, tenantID string, page *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error) {
	return s.commodore.AdminListAPITokens(ctx, tenantID, false, page)
}

func (s *liveTenantInspectSource) DiagnoseWebhooks(ctx context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error) {
	return s.bosun.DiagnoseWebhooks(ctx, tenantID)
}

func (s *liveTenantInspectSource) StreamsStatus(ctx context.Context, tenantID string, streamIDs []string) (*periscopepb.StreamsStatusResponse, error) {
	return s.periscope.GetStreamsStatus(ctx, tenantID, streamIDs)
}

func (s *liveTenantInspectSource) IngestSessions(ctx context.Context, req *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error) {
	return s.periscope.ListTenantIngestSessions(ctx, req)
}

func (s *liveTenantInspectSource) TenantActivity(ctx context.Context, tenantID string, since, until time.Time) (*periscopepb.ListTenantActivityResponse, error) {
	return s.periscope.ListTenantActivity(ctx, &periscopeclient.TimeRangeOpts{StartTime: since, EndTime: until}, []string{tenantID}, 1)
}

func (s *liveTenantInspectSource) APIUsage(ctx context.Context, tenantID string, since, until time.Time, after *string) (*periscopepb.GetAPIUsageResponse, error) {
	return s.periscope.GetAPIUsage(ctx, tenantID, nil, nil, nil, &periscopeclient.TimeRangeOpts{StartTime: since, EndTime: until},
		&periscopeclient.CursorPaginationOpts{First: operatorListPageSize, After: after}, false)
}

func (s *liveTenantInspectSource) ContainmentServices() containmentServices {
	return containmentServices{commodore: s.commodore, quartermaster: s.quartermaster, bosun: s.bosun}
}

func inspectTime(ts *timestamppb.Timestamp) string {
	if ts == nil || ts.AsTime().Unix() <= 0 {
		return ""
	}
	return ts.AsTime().UTC().Format(time.RFC3339)
}

// runTenantInspect collects every section it can. A section whose read fails
// is recorded in Errors and the command exits non-zero after printing the
// rest, so a partial read is never mistaken for a quiet account.
func runTenantInspect(ctx context.Context, w io.Writer, src tenantInspectSource, jwt, tenantID string, opts tenantInspectOptions) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if opts.Since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	until := now().UTC()
	since := until.Add(-opts.Since)
	operator := func() (context.Context, context.CancelFunc) { return adminRPCContext(ctx, jwt) }
	service := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 30*time.Second) }

	cctx, cancel := operator()
	err := src.RecordInspectRead(cctx, tenantID)
	cancel()
	if err != nil {
		return err
	}

	r := &tenantInspectReport{TenantID: tenantID, Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339)}
	fail := func(format string, args ...any) { r.Errors = append(r.Errors, fmt.Sprintf(format, args...)) }

	collectInspectAccount(operator, src, r, fail)
	collectInspectStreams(operator, service, src, r, fail)
	collectInspectIngest(service, src, r, since, fail)
	collectInspectEndpoints(operator, src, r, since, fail)
	collectInspectAPI(operator, service, src, r, since, until, fail)
	collectInspectUsage(service, src, r, since, until, fail)
	collectInspectHistory(operator, src, r, fail)
	collectInspectContainment(operator, src, r, fail)
	normalizeInspectReport(r)
	if opts.Check {
		r.Findings = evaluateInspectRules(r)
	}

	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	} else {
		writeTenantInspectText(w, r, opts.Check)
	}
	if len(r.Errors) > 0 {
		return fmt.Errorf("tenant inspection incomplete: %s", strings.Join(r.Errors, "; "))
	}
	return nil
}

type rpcContext func() (context.Context, context.CancelFunc)

func collectInspectAccount(operator rpcContext, src tenantInspectSource, r *tenantInspectReport, fail func(string, ...any)) {
	cctx, cancel := operator()
	tenant, err := src.GetTenant(cctx, r.TenantID)
	cancel()
	if err != nil {
		fail("read tenant: %v", err)
	} else if t := tenant.GetTenant(); t != nil {
		r.Account.Name = t.GetName()
		r.Account.CreatedAt = inspectTime(t.GetCreatedAt())
		r.Account.Active = t.GetIsActive()
		r.Account.DeploymentTier = t.GetDeploymentTier()
	}

	after := ""
	for {
		cctx, cancel = operator()
		page, listErr := src.ListTenantUsers(cctx, &commodorepb.AdminListTenantUsersRequest{TenantId: r.TenantID, Limit: operatorListPageSize, AfterUserId: after})
		cancel()
		if listErr != nil {
			fail("list users: %v", listErr)
			break
		}
		for _, u := range page.GetUsers() {
			user := inspectUser{UserID: u.GetUserId(), Email: u.GetEmail(), Role: u.GetRole(), Active: u.GetIsActive(), Verified: u.GetVerified(),
				PlatformOperator: u.GetPlatformOperator(), CreatedAt: inspectTime(u.GetCreatedAt()), LastLoginAt: inspectTime(u.GetLastLoginAt()), Wallets: []inspectWallet{}}
			for _, wallet := range u.GetWallets() {
				user.Wallets = append(user.Wallets, inspectWallet{Chain: wallet.GetChainType(), Address: wallet.GetAddress(),
					CreatedAt: inspectTime(wallet.GetCreatedAt()), LastAuthAt: inspectTime(wallet.GetLastAuthAt())})
			}
			r.Account.Users = append(r.Account.Users, user)
		}
		if !page.GetHasMore() || len(page.GetUsers()) == 0 {
			break
		}
		next := page.GetUsers()[len(page.GetUsers())-1].GetUserId()
		if next <= after {
			fail("list users: listing did not advance past %q", after)
			break
		}
		after = next
	}
	r.Account.SignupMethod = inspectSignupMethod(r.Account.Users)

	cctx, cancel = operator()
	billing, err := src.DiagnoseBilling(cctx, r.TenantID)
	cancel()
	if err != nil {
		fail("read billing: %v", err)
		return
	}
	r.Account.SubscriptionStatus = billing.GetStatus()
	r.Account.BillingTier = billing.GetTier()
	r.Account.BillingModel = billing.GetBillingModel()
	for _, b := range billing.GetBalances() {
		r.Account.Balances = append(r.Account.Balances, inspectBalance{Cents: b.GetBalanceCents(), Currency: b.GetCurrency()})
	}
}

// inspectSignupMethod names how the oldest user signed up. A user without an
// email, or whose wallet was linked within inspectWalletSignupWindow of the
// user's creation, signed up with the wallet and may have linked an email
// later; any other user signed up with email.
func inspectSignupMethod(users []inspectUser) string {
	if len(users) == 0 {
		return "unknown"
	}
	first := users[0]
	for _, u := range users[1:] {
		if u.CreatedAt != "" && (first.CreatedAt == "" || u.CreatedAt < first.CreatedAt) {
			first = u
		}
	}
	if first.Email == "" && len(first.Wallets) > 0 {
		return "wallet"
	}
	created, err := time.Parse(time.RFC3339, first.CreatedAt)
	if err == nil {
		for _, wallet := range first.Wallets {
			linked, linkErr := time.Parse(time.RFC3339, wallet.CreatedAt)
			if linkErr == nil && linked.Sub(created).Abs() <= inspectWalletSignupWindow {
				return "wallet"
			}
		}
	}
	if first.Email == "" {
		return "unknown"
	}
	return "email"
}

func collectInspectStreams(operator, service rpcContext, src tenantInspectSource, r *tenantInspectReport, fail func(string, ...any)) {
	after := ""
	for {
		cctx, cancel := operator()
		page, err := src.ListTenantStreams(cctx, &commodorepb.AdminListTenantStreamsRequest{TenantId: r.TenantID, Limit: operatorListPageSize, AfterStreamId: after})
		cancel()
		if err != nil {
			fail("list streams: %v", err)
			break
		}
		for _, s := range page.GetStreams() {
			r.Streams = append(r.Streams, inspectStream{
				StreamID: s.GetStreamId(), InternalName: s.GetInternalName(), Title: s.GetTitle(), CreatedAt: inspectTime(s.GetCreatedAt()),
				IngestMode: s.GetIngestMode(), RecordingEnabled: s.GetRecordingEnabled(), DVRChapterMode: s.GetDvrChapterMode(), AlwaysOn: s.GetAlwaysOn(),
				ClaimClusterID: s.GetActiveClusterId(), ClaimNodeID: s.GetNodeId(), ClaimRenewedAt: s.GetClaimUpdatedAt(), LastClusterID: s.GetLastClusterId(),
			})
		}
		if !page.GetHasMore() || len(page.GetStreams()) == 0 {
			break
		}
		next := page.GetStreams()[len(page.GetStreams())-1].GetStreamId()
		if next <= after {
			fail("list streams: listing did not advance past %q", after)
			break
		}
		after = next
	}
	if len(r.Streams) == 0 {
		return
	}
	ids := make([]string, 0, len(r.Streams))
	for _, s := range r.Streams {
		ids = append(ids, s.StreamID)
	}
	cctx, cancel := service()
	statuses, err := src.StreamsStatus(cctx, r.TenantID, ids)
	cancel()
	if err != nil {
		fail("read stream live state: %v", err)
		return
	}
	for i := range r.Streams {
		st := statuses.GetStatuses()[r.Streams[i].StreamID]
		if st == nil {
			continue
		}
		r.Streams[i].Status = st.GetStatus()
		r.Streams[i].LastStartedAt = inspectTime(st.GetStartedAt())
		r.Streams[i].LastEndedAt = inspectTime(st.GetEndedAt())
	}
}

func collectInspectIngest(service rpcContext, src tenantInspectSource, r *tenantInspectReport, since time.Time, fail func(string, ...any)) {
	cctx, cancel := service()
	resp, err := src.IngestSessions(cctx, &periscopepb.ListTenantIngestSessionsRequest{TenantId: r.TenantID, Since: timestamppb.New(since)})
	cancel()
	if err != nil {
		fail("read ingest sessions: %v", err)
		return
	}
	for _, s := range resp.GetStarts() {
		r.Ingest.Starts = append(r.Ingest.Starts, inspectIngestStart{StartedAt: inspectTime(s.GetStartedAt()), StreamID: s.GetStreamId(), StreamName: s.GetStreamName(),
			NodeID: s.GetNodeId(), ClusterID: s.GetClusterId(), Protocol: s.GetProtocol(), SourceAddress: s.GetSourceAddress(), CountryCode: strings.Trim(s.GetCountryCode(), "\x00"), City: s.GetCity()})
	}
	for _, e := range resp.GetEnds() {
		r.Ingest.Ends = append(r.Ingest.Ends, inspectIngestEnd{StreamID: e.GetStreamId(), StreamName: e.GetStreamName(), NodeID: e.GetNodeId(), ClusterID: e.GetClusterId(),
			StartedAt: inspectTime(e.GetStartedAt()), EndedAt: inspectTime(e.GetEndedAt()), ClosedReason: e.GetClosedReason(),
			DownloadedBytes: e.GetDownloadedBytes(), UploadedBytes: e.GetUploadedBytes()})
	}
	r.Ingest.StartsTruncated, r.Ingest.EndsTruncated = resp.GetStartsTruncated(), resp.GetEndsTruncated()
}

func collectInspectEndpoints(operator rpcContext, src tenantInspectSource, r *tenantInspectReport, since time.Time, fail func(string, ...any)) {
	cctx, cancel := operator()
	inv, err := src.GetTenantInventory(cctx, &commodorepb.AdminGetTenantInventoryRequest{TenantId: r.TenantID, Since: timestamppb.New(since)})
	cancel()
	if err != nil {
		fail("read sources, push targets and stored media: %v", err)
	} else {
		for _, e := range inv.GetEndpoints() {
			r.Endpoints = append(r.Endpoints, inspectEndpoint{Kind: e.GetKind(), ID: e.GetId(), StreamID: e.GetStreamId(), Scheme: e.GetScheme(), Host: e.GetHost(),
				Enabled: e.GetEnabled(), Status: e.GetStatus(), Platform: e.GetPlatform(), CreatedAt: inspectTime(e.GetCreatedAt()),
				LastUsedAt: inspectTime(e.GetLastUsedAt()), Unreadable: e.GetUnreadable()})
		}
		r.EndpointsTruncated = inv.GetEndpointsTruncated()
		for _, a := range inv.GetArtifacts() {
			r.Artifacts = append(r.Artifacts, inspectArtifacts{Kind: a.GetKind(), Count: a.GetCount(), SizeBytes: a.GetSizeBytes(), CreatedSince: a.GetCreatedSince()})
		}
	}

	cctx, cancel = operator()
	hooks, err := src.DiagnoseWebhooks(cctx, r.TenantID)
	cancel()
	if err != nil {
		fail("read webhooks: %v", err)
		return
	}
	for _, item := range hooks.GetEndpoints() {
		ep := item.GetEndpoint()
		endpoint := inspectEndpoint{Kind: "webhook", ID: ep.GetId(), Enabled: ep.GetStatus() == bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED,
			Status: ep.GetStatus().String(), CreatedAt: inspectTime(ep.GetCreatedAt()), LastUsedAt: inspectTime(ep.GetLastSuccessAt())}
		if scheme, host, ok := restream.SchemeHost(ep.GetUrl()); ok {
			endpoint.Scheme, endpoint.Host = scheme, host
		} else {
			endpoint.Unreadable = "unparseable"
		}
		r.Endpoints = append(r.Endpoints, endpoint)
	}
}

func collectInspectAPI(operator, service rpcContext, src tenantInspectSource, r *tenantInspectReport, since, until time.Time, fail func(string, ...any)) {
	// collectPages owns cursor advancement; each page call uses the operator context.
	err := collectPages(context.Background(), "", func(_ context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		cctx, cancel := operator()
		defer cancel()
		resp, err := src.ListAPITokens(cctx, r.TenantID, page)
		if err != nil {
			return nil, err
		}
		for _, t := range resp.GetTokens() {
			r.API.Tokens = append(r.API.Tokens, inspectAPIToken{ID: t.GetId(), Name: t.GetTokenName(), Status: t.GetStatus(), Permissions: t.GetPermissions(),
				CreatedAt: inspectTime(t.GetCreatedAt()), LastUsedAt: inspectTime(t.GetLastUsedAt()), ExpiresAt: inspectTime(t.GetExpiresAt())})
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		fail("list API tokens: %v", err)
	}

	type opKey struct{ auth, kind, name string }
	ops := map[opKey]*inspectAPIOperation{}
	var after *string
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page == inspectAPIUsageMaxPages {
			r.API.OperationsTruncated = true
			break
		}
		cctx, cancel := service()
		resp, err := src.APIUsage(cctx, r.TenantID, since, until, after)
		cancel()
		if err != nil {
			fail("read API usage: %v", err)
			break
		}
		for _, rec := range resp.GetRecords() {
			k := opKey{rec.GetAuthType(), rec.GetOperationType(), rec.GetOperationName()}
			op := ops[k]
			if op == nil {
				op = &inspectAPIOperation{AuthType: k.auth, OperationType: k.kind, OperationName: k.name}
				ops[k] = op
			}
			op.Requests += rec.GetRequestCount()
			op.Errors += rec.GetErrorCount()
		}
		p := resp.GetPagination()
		if !p.GetHasNextPage() || p.GetEndCursor() == "" {
			break
		}
		cursor := p.GetEndCursor()
		if seen[cursor] {
			fail("read API usage: listing did not advance past cursor %q", cursor)
			break
		}
		seen[cursor] = true
		after = &cursor
	}
	for _, op := range ops {
		r.API.Operations = append(r.API.Operations, *op)
	}
	slices.SortFunc(r.API.Operations, func(a, b inspectAPIOperation) int {
		if a.Requests != b.Requests {
			if a.Requests > b.Requests {
				return -1
			}
			return 1
		}
		return strings.Compare(a.AuthType+"\x00"+a.OperationType+"\x00"+a.OperationName, b.AuthType+"\x00"+b.OperationType+"\x00"+b.OperationName)
	})
}

func collectInspectUsage(service rpcContext, src tenantInspectSource, r *tenantInspectReport, since, until time.Time, fail func(string, ...any)) {
	cctx, cancel := service()
	resp, err := src.TenantActivity(cctx, r.TenantID, since, until)
	cancel()
	if err != nil {
		fail("read viewer and egress totals: %v", err)
		return
	}
	for _, a := range resp.GetTenants() {
		if a.GetTenantId() != r.TenantID {
			continue
		}
		r.Usage = inspectUsage{IngestHours: a.GetIngestHours(), ViewerHours: a.GetViewerHours(), EgressGB: a.GetEgressGb(), UniqueViewers: a.GetUniqueViewers(),
			ViewerSessions: a.GetTotalSessions(), APIRequests: a.GetApiRequests(), APIErrors: a.GetApiErrors(), LiveStreams: a.GetLiveStreams(), CurrentViewers: a.GetCurrentViewers()}
	}
}

func collectInspectHistory(operator rpcContext, src tenantInspectSource, r *tenantInspectReport, fail func(string, ...any)) {
	cctx, cancel := operator()
	resp, err := src.ListAccountHistory(cctx, &commodorepb.AdminListAccountHistoryRequest{TenantId: r.TenantID, Limit: operatorListPageSize})
	cancel()
	if err != nil {
		fail("read operator history: %v", err)
		return
	}
	for _, e := range resp.GetEntries() {
		r.History = append(r.History, inspectHistoryEntry{At: inspectTime(e.GetCreatedAt()), Action: e.GetAction(), TargetID: e.GetTargetId(), ActorID: e.GetActorUserId(), Reason: e.GetReason()})
	}
	r.HistoryHasMore = resp.GetHasMore()
	if state := resp.GetAccountState(); state != nil {
		r.Account.SuspendedAt = inspectTime(state.GetSuspendedAt())
		r.Account.SuspendedBy = state.GetSuspendedBy()
		r.Account.SuspensionSync = state.GetSuspensionSync()
		r.Account.ClosedAt = inspectTime(state.GetClosedAt())
		r.Account.ClosureSync = state.GetClosureSync()
	}
}

// collectInspectContainment adds what the tenant can still use, and the operator
// history that Quartermaster and Bosun keep.
func collectInspectContainment(operator rpcContext, src tenantInspectSource, r *tenantInspectReport, fail func(string, ...any)) {
	r.Containment = collectContainment(operator, src.ContainmentServices(), r.TenantID, false)
	for _, err := range r.Containment.Errors {
		fail("containment: %s", err)
	}
	r.Containment.Errors = nil
	r.History = append(r.History, r.Containment.history...)
	slices.SortStableFunc(r.History, func(a, b inspectHistoryEntry) int { return strings.Compare(b.At, a.At) })
}

// normalizeInspectReport turns nil lists into empty ones so the JSON shape
// does not depend on which sections were empty.
func normalizeInspectReport(r *tenantInspectReport) {
	if r.Account.Users == nil {
		r.Account.Users = []inspectUser{}
	}
	if r.Account.Balances == nil {
		r.Account.Balances = []inspectBalance{}
	}
	if r.Streams == nil {
		r.Streams = []inspectStream{}
	}
	if r.Ingest.Starts == nil {
		r.Ingest.Starts = []inspectIngestStart{}
	}
	if r.Ingest.Ends == nil {
		r.Ingest.Ends = []inspectIngestEnd{}
	}
	if r.Endpoints == nil {
		r.Endpoints = []inspectEndpoint{}
	}
	if r.API.Operations == nil {
		r.API.Operations = []inspectAPIOperation{}
	}
	if r.API.Tokens == nil {
		r.API.Tokens = []inspectAPIToken{}
	}
	if r.Artifacts == nil {
		r.Artifacts = []inspectArtifacts{}
	}
	if r.History == nil {
		r.History = []inspectHistoryEntry{}
	}
}

func writeTenantInspectText(w io.Writer, r *tenantInspectReport, checked bool) {
	name := r.Account.Name
	if name == "" {
		name = r.TenantID
	}
	ux.Heading(w, fmt.Sprintf("Tenant %s (%s)", name, r.TenantID))
	_, _ = fmt.Fprintf(w, "  window %s to %s\n", r.Since, r.Until)
	a := r.Account
	_, _ = fmt.Fprintf(w, "  created=%s active=%t signup=%s deployment_tier=%s\n", dashIfEmpty(a.CreatedAt), a.Active, a.SignupMethod, dashIfEmpty(a.DeploymentTier))
	_, _ = fmt.Fprintf(w, "  subscription=%s billing_tier=%s billing_model=%s", dashIfEmpty(a.SubscriptionStatus), dashIfEmpty(a.BillingTier), dashIfEmpty(a.BillingModel))
	for _, b := range a.Balances {
		_, _ = fmt.Fprintf(w, " balance=%d %s cents", b.Cents, b.Currency)
	}
	_, _ = fmt.Fprintln(w)
	if a.SuspendedAt != "" {
		_, _ = fmt.Fprintf(w, "  suspended=%s by=%s\n", a.SuspendedAt, dashIfEmpty(a.SuspendedBy))
	}
	if a.SuspensionSync != "" {
		_, _ = fmt.Fprintf(w, "  suspension_sync=%s\n", a.SuspensionSync)
	}
	if a.ClosedAt != "" {
		_, _ = fmt.Fprintf(w, "  closed=%s closure_sync=%s\n", a.ClosedAt, dashIfEmpty(a.ClosureSync))
	}

	_, _ = fmt.Fprintf(w, "\nUsers (%d)\n", len(a.Users))
	for _, u := range a.Users {
		_, _ = fmt.Fprintf(w, "  %s email=%s role=%s active=%t verified=%t created=%s last_login=%s", u.UserID, dashIfEmpty(u.Email), u.Role, u.Active, u.Verified, dashIfEmpty(u.CreatedAt), dashIfEmpty(u.LastLoginAt))
		if u.PlatformOperator {
			_, _ = fmt.Fprint(w, " platform-operator")
		}
		_, _ = fmt.Fprintln(w)
		for _, wallet := range u.Wallets {
			_, _ = fmt.Fprintf(w, "    wallet %s:%s linked=%s last_auth=%s\n", wallet.Chain, wallet.Address, dashIfEmpty(wallet.CreatedAt), dashIfEmpty(wallet.LastAuthAt))
		}
	}

	_, _ = fmt.Fprintf(w, "\nStreams (%d)\n", len(r.Streams))
	for _, s := range r.Streams {
		_, _ = fmt.Fprintf(w, "  %s %q stream_id=%s created=%s ingest=%s recording=%t always_on=%t\n", s.InternalName, s.Title, s.StreamID, dashIfEmpty(s.CreatedAt), s.IngestMode, s.RecordingEnabled, s.AlwaysOn)
		_, _ = fmt.Fprintf(w, "    state=%s last_started=%s last_ended=%s", dashIfEmpty(s.Status), dashIfEmpty(s.LastStartedAt), dashIfEmpty(s.LastEndedAt))
		if s.ClaimClusterID != "" {
			_, _ = fmt.Fprintf(w, " claim cluster=%s node=%s renewed=%s", s.ClaimClusterID, dashIfEmpty(s.ClaimNodeID), dashIfEmpty(s.ClaimRenewedAt))
		} else if s.LastClusterID != "" {
			_, _ = fmt.Fprintf(w, " last_cluster=%s", s.LastClusterID)
		}
		_, _ = fmt.Fprintln(w)
	}

	_, _ = fmt.Fprintf(w, "\nIngest starts in window (%d", len(r.Ingest.Starts))
	if r.Ingest.StartsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, s := range r.Ingest.Starts {
		_, _ = fmt.Fprintf(w, "  %s %s node=%s cluster=%s protocol=%s source=%s country=%s city=%s\n", s.StartedAt, s.StreamName, dashIfEmpty(s.NodeID), dashIfEmpty(s.ClusterID),
			dashIfEmpty(s.Protocol), dashIfEmpty(s.SourceAddress), dashIfEmpty(s.CountryCode), dashIfEmpty(s.City))
	}
	_, _ = fmt.Fprintf(w, "\nIngest sessions ended in window (%d", len(r.Ingest.Ends))
	if r.Ingest.EndsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, e := range r.Ingest.Ends {
		_, _ = fmt.Fprintf(w, "  %s to %s %s node=%s reason=%s downloaded=%d uploaded=%d\n", e.StartedAt, e.EndedAt, e.StreamName, dashIfEmpty(e.NodeID), dashIfEmpty(e.ClosedReason), e.DownloadedBytes, e.UploadedBytes)
	}

	_, _ = fmt.Fprintf(w, "\nEndpoints, scheme and host only (%d", len(r.Endpoints))
	if r.EndpointsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, e := range r.Endpoints {
		target := e.Scheme + "://" + e.Host
		switch {
		case e.Unreadable != "":
			target = "(" + e.Unreadable + ")"
		case e.Host == "":
			target = e.Scheme + ":"
		}
		_, _ = fmt.Fprintf(w, "  %s %s %s enabled=%t", e.Kind, e.ID, target, e.Enabled)
		if e.Platform != "" {
			_, _ = fmt.Fprintf(w, " platform=%s", e.Platform)
		}
		if e.Status != "" {
			_, _ = fmt.Fprintf(w, " status=%s", e.Status)
		}
		_, _ = fmt.Fprintf(w, " created=%s last_used=%s\n", dashIfEmpty(e.CreatedAt), dashIfEmpty(e.LastUsedAt))
	}

	_, _ = fmt.Fprintf(w, "\nAPI usage in window by operation (%d", len(r.API.Operations))
	if r.API.OperationsTruncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, op := range r.API.Operations {
		_, _ = fmt.Fprintf(w, "  %s %s %s requests=%d errors=%d\n", dashIfEmpty(op.AuthType), dashIfEmpty(op.OperationType), dashIfEmpty(op.OperationName), op.Requests, op.Errors)
	}
	_, _ = fmt.Fprintf(w, "\nAPI tokens (%d)\n", len(r.API.Tokens))
	for _, t := range r.API.Tokens {
		_, _ = fmt.Fprintf(w, "  %s (%s) status=%s scopes=%s created=%s last_used=%s expires=%s\n", ux.Text(t.Name), t.ID, t.Status, strings.Join(t.Permissions, ","), dashIfEmpty(t.CreatedAt), dashIfEmpty(t.LastUsedAt), dashIfEmpty(t.ExpiresAt))
	}

	u := r.Usage
	_, _ = fmt.Fprintln(w, "\nUsage in window")
	_, _ = fmt.Fprintf(w, "  ingest_hours=%.2f viewer_hours=%.2f egress_gb=%.3f unique_viewers=%d viewer_sessions=%d api_requests=%d api_errors=%d live_now=%d viewers_now=%d\n",
		u.IngestHours, u.ViewerHours, u.EgressGB, u.UniqueViewers, u.ViewerSessions, u.APIRequests, u.APIErrors, u.LiveStreams, u.CurrentViewers)
	for _, art := range r.Artifacts {
		_, _ = fmt.Fprintf(w, "  %s count=%d size_bytes=%d created_in_window=%d\n", art.Kind, art.Count, art.SizeBytes, art.CreatedSince)
	}

	_, _ = fmt.Fprintf(w, "\nOperator history (%d", len(r.History))
	if r.HistoryHasMore {
		_, _ = fmt.Fprint(w, ", more with 'admin tenants history'")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, h := range r.History {
		_, _ = fmt.Fprintf(w, "  %s %s target=%s actor=%s %q\n", h.At, h.Action, h.TargetID, h.ActorID, h.Reason)
	}

	writeContainmentInventory(w, r.Containment.Items, r.Containment.Access, r.Containment.AccessTruncated)

	if checked {
		_, _ = fmt.Fprintf(w, "\nFindings (%d)\n", len(r.Findings))
		if len(r.Findings) == 0 {
			_, _ = fmt.Fprintln(w, "  none")
		}
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(w, "  [%s] %s: %s\n", f.Rule, f.Subject, f.Detail)
		}
	}
	if len(r.Errors) > 0 {
		_, _ = fmt.Fprintf(w, "\nIncomplete reads (%d)\n", len(r.Errors))
		for _, e := range r.Errors {
			_, _ = fmt.Fprintf(w, "  %s\n", e)
		}
	}
}
