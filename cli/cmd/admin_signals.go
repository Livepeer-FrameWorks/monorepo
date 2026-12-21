package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// signalsVersion is the snapshot format written by --write and read by --diff.
	signalsVersion = 1
	// signalsSignupTenantLimit is the most new tenants whose signup address and
	// first ingest Periscope reads in one request.
	signalsSignupTenantLimit = 2000
	// signalsPeriscopeLimit is the most rows per Periscope list.
	signalsPeriscopeLimit = 20000
	// signalsEndpointParallelism bounds the per-tenant endpoint reads in flight.
	signalsEndpointParallelism = 8
)

// platformSignalsSource is every read `admin signals` makes. Each one is an
// existing read-only operator RPC of the service that owns the data.
type platformSignalsSource interface {
	RecordSignalsRead(ctx context.Context) error
	ListTenants(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error)
	ListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error)
	PlatformSignals(ctx context.Context, req *periscopepb.GetPlatformSignalsRequest) (*periscopepb.GetPlatformSignalsResponse, error)
	GetTenantInventory(ctx context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error)
	DiagnoseWebhooks(ctx context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error)
	// ListNodes is read with the manifest service token: an operator JWT would
	// only list the operator tenant's own nodes.
	ListNodes(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
	ListNodeFingerprints(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodeFingerprintsResponse, error)
}

type platformSignalsOptions struct {
	Since     time.Duration
	Top       int
	Check     bool
	JSON      bool
	WritePath string
	DiffPath  string
	Now       func() time.Time
}

type signalsSignup struct {
	TenantID     string `json:"tenant_id"`
	Name         string `json:"name"`
	CreatedAt    string `json:"created_at"`
	Active       bool   `json:"active"`
	SignupMethod string `json:"signup_method"` // email, wallet or unknown.
	Users        int    `json:"users"`
	Verified     bool   `json:"verified"`
	// SignupIPBucket is the /24 (IPv4) or /48 (IPv6) of the account's first
	// recorded sign-up or sign-in.
	SignupIPBucket  string   `json:"signup_ip_bucket,omitempty"`
	FirstIngestAt   string   `json:"first_ingest_at,omitempty"`
	IngestStarts    uint64   `json:"ingest_starts"`
	IngestAddresses []string `json:"ingest_addresses"`
	IngestCountries []string `json:"ingest_countries"`
}

type signalsSignupHour struct {
	Hour    string `json:"hour"`
	Email   int    `json:"email"`
	Wallet  int    `json:"wallet"`
	Unknown int    `json:"unknown"`
}

func (h signalsSignupHour) total() int { return h.Email + h.Wallet + h.Unknown }

// signalsCluster is a value more than one new tenant shares.
type signalsCluster struct {
	Kind    string   `json:"kind"` // signup_ip_bucket, ingest_address or ingest_country.
	Value   string   `json:"value"`
	Tenants []string `json:"tenants"`
}

type signalsSignups struct {
	Tenants []signalsSignup     `json:"tenants"`
	PerHour []signalsSignupHour `json:"per_hour"`
	// Clusters lists values at least two new tenants share.
	Clusters []signalsCluster `json:"clusters"`
	// ActivityTruncated marks that only the first signalsSignupTenantLimit new
	// tenants had their address and ingest read.
	ActivityTruncated bool `json:"activity_truncated,omitempty"`
}

type signalsTenant struct {
	TenantID                string  `json:"tenant_id"`
	Name                    string  `json:"name,omitempty"`
	CreatedAt               string  `json:"created_at,omitempty"`
	IngestSeconds           uint64  `json:"ingest_seconds"`
	EgressBytes             uint64  `json:"egress_bytes"`
	LivepeerSeconds         float64 `json:"livepeer_seconds"`
	LocalTranscodeSeconds   float64 `json:"local_transcode_seconds"`
	APIRequests             uint64  `json:"api_requests"`
	APIErrors               uint64  `json:"api_errors"`
	APIDurationMS           uint64  `json:"api_duration_ms"`
	APIComplexity           uint64  `json:"api_complexity"`
	DVRFailures             uint64  `json:"dvr_failures"`
	AnomalousIngestSessions uint64  `json:"anomalous_ingest_sessions"`
	// API errors by class; one request probing many IDs adds one per probe.
	APINotFound        uint64 `json:"api_not_found"`
	APIForbidden       uint64 `json:"api_forbidden"`
	APIInvalidArgument uint64 `json:"api_invalid_argument"`
	APIUnauthenticated uint64 `json:"api_unauthenticated"`
}

type signalsSharedPublisher struct {
	SourceAddress string   `json:"source_address"`
	TenantCount   uint64   `json:"tenant_count"`
	Tenants       []string `json:"tenants"`
	Starts        uint64   `json:"starts"`
	Countries     []string `json:"countries"`
}

// signalsEndpoint is one tenant-supplied URL as scheme and host only.
type signalsEndpoint struct {
	TenantID string `json:"tenant_id"`
	inspectEndpoint
}

func (e signalsEndpoint) key() string {
	target := e.Scheme + "://" + e.Host
	if e.Unreadable != "" {
		target = "(" + e.Unreadable + ")"
	}
	return fmt.Sprintf("tenant %s %s %s %s", e.TenantID, e.Kind, e.ID, target)
}

type signalsNode struct {
	NodeID           string `json:"node_id"`
	ClusterID        string `json:"cluster_id"`
	NodeType         string `json:"node_type"`
	Status           string `json:"status,omitempty"`
	EnrollmentOrigin string `json:"enrollment_origin,omitempty"`
	OwnerTenantID    string `json:"owner_tenant_id,omitempty"`
	ExternalIP       string `json:"external_ip,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	LastHeartbeat    string `json:"last_heartbeat,omitempty"`
}

func (n signalsNode) key() string {
	return fmt.Sprintf("node %s cluster=%s type=%s origin=%s owner=%s", n.NodeID, n.ClusterID, n.NodeType, dashIfEmpty(n.EnrollmentOrigin), dashIfEmpty(n.OwnerTenantID))
}

// signalsFingerprint is one node fingerprint binding; the machine and MAC
// hashes are cut to their first 12 hex digits.
type signalsFingerprint struct {
	FingerprintID     string `json:"fingerprint_id"`
	NodeID            string `json:"node_id"`
	TenantID          string `json:"tenant_id"`
	ClusterID         string `json:"cluster_id,omitempty"`
	MachineHash       string `json:"machine_hash,omitempty"`
	MacsHash          string `json:"macs_hash,omitempty"`
	MachineDuplicates int32  `json:"machine_duplicates,omitempty"`
	MacsDuplicates    int32  `json:"macs_duplicates,omitempty"`
	HasIdentityKey    bool   `json:"has_identity_key"`
	FirstSeen         string `json:"first_seen,omitempty"`
	LastSeen          string `json:"last_seen,omitempty"`
}

func (f signalsFingerprint) key() string {
	return fmt.Sprintf("binding %s node=%s tenant=%s machine=%s macs=%s identity_key=%t", f.FingerprintID, f.NodeID, f.TenantID, dashIfEmpty(f.MachineHash), dashIfEmpty(f.MacsHash), f.HasIdentityKey)
}

type signalsAuthFailure struct {
	IPBucket string   `json:"ip_bucket"`
	Failures uint64   `json:"failures"`
	Accounts uint64   `json:"accounts"`
	Tenants  uint64   `json:"tenants"`
	Reasons  []string `json:"reasons"`
	LastAt   string   `json:"last_at,omitempty"`
}

// signalsAPIAuthFailure is the public API calls Bridge rejected from one
// address prefix on one route for one reason.
type signalsAPIAuthFailure struct {
	IPPrefix string `json:"ip_prefix"`
	Surface  string `json:"surface"`
	Reason   string `json:"reason"`
	Failures uint64 `json:"failures"`
	FirstAt  string `json:"first_at,omitempty"`
	LastAt   string `json:"last_at,omitempty"`
}

// signalsIngestRefusal is the publishes Foghorn refused from one address
// prefix over one protocol for one reason, with the tenants whose valid
// stream keys they presented.
type signalsIngestRefusal struct {
	IPPrefix string   `json:"ip_prefix"`
	Protocol string   `json:"protocol"`
	Reason   string   `json:"reason"`
	Refusals uint64   `json:"refusals"`
	Tenants  []string `json:"tenants"`
	FirstAt  string   `json:"first_at,omitempty"`
	LastAt   string   `json:"last_at,omitempty"`
}

// signalsAPIRefusalOperation is one tenant's NotFound and Forbidden answers on
// one operation: sorted GraphQL root fields, or the MCP tool name.
type signalsAPIRefusalOperation struct {
	TenantID    string `json:"tenant_id"`
	Operation   string `json:"operation"`
	NotFound    uint64 `json:"not_found"`
	Forbidden   uint64 `json:"forbidden"`
	ActiveHours uint64 `json:"active_hours"`
	Callers     uint64 `json:"callers"`
}

type platformSignalsReport struct {
	Version                   int                      `json:"version"`
	CollectedAt               string                   `json:"collected_at"`
	Since                     string                   `json:"since"`
	Until                     string                   `json:"until"`
	Signups                   signalsSignups           `json:"signups"`
	Tenants                   []signalsTenant          `json:"tenants"`
	TenantsTruncated          bool                     `json:"tenants_truncated,omitempty"`
	SharedPublishers          []signalsSharedPublisher `json:"shared_publishers"`
	SharedPublishersTruncated bool                     `json:"shared_publishers_truncated,omitempty"`
	Endpoints                 []signalsEndpoint        `json:"endpoints"`
	// EndpointsTruncated lists tenants with more endpoints than one inventory read returns.
	EndpointsTruncated       []string                `json:"endpoints_truncated,omitempty"`
	Nodes                    []signalsNode           `json:"nodes"`
	Fingerprints             []signalsFingerprint    `json:"fingerprints"`
	AuthFailures             []signalsAuthFailure    `json:"auth_failures"`
	AuthFailuresTruncated    bool                    `json:"auth_failures_truncated,omitempty"`
	APIAuthFailures          []signalsAPIAuthFailure `json:"api_auth_failures"`
	APIAuthFailuresTruncated bool                    `json:"api_auth_failures_truncated,omitempty"`
	IngestRefusals           []signalsIngestRefusal  `json:"ingest_refusals"`
	IngestRefusalsTruncated  bool                    `json:"ingest_refusals_truncated,omitempty"`
	// APIRefusalOperations is each tenant's NotFound and Forbidden answers per operation.
	APIRefusalOperations          []signalsAPIRefusalOperation `json:"api_refusal_operations,omitempty"`
	APIRefusalOperationsTruncated bool                         `json:"api_refusal_operations_truncated,omitempty"`
	Findings                      []inspectFinding             `json:"findings,omitempty"`
	Diff                          *signalsDiff                 `json:"diff,omitempty"`
	Errors                        []string                     `json:"errors,omitempty"`
}

func newAdminSignalsCmd() *cobra.Command {
	var since string
	opts := platformSignalsOptions{}
	cmd := &cobra.Command{
		Use:   "signals",
		Short: "Collect platform-wide abuse signals: signups, heavy tenants, risky endpoints, node enrollments, sign-in failures, API rejections, refused publishes",
		Long: `Collect raw abuse and attack signals across every tenant for a platform
operator over a window:

  - signups per hour by method (email or wallet), the sign-up address prefix
    and first ingest of each new account, and addresses or countries that
    several new accounts share
  - per-tenant ingest hours, egress, Livepeer and local transcoding, API
    requests, errors, NotFound, Forbidden, invalid-argument and
    unauthenticated errors, summed duration and complexity, failed DVR
    recordings and ingest sessions closed without a final end (top tenants
    per metric in the text output, every tenant in --output json)
  - publisher addresses that ingested for more than one tenant
  - every tenant's stream sources, push targets and webhooks as scheme and
    host only
  - node enrollments and node fingerprint bindings
  - rejected sign-ins to existing accounts per address prefix
  - public API calls Bridge rejected (bad credentials or tokens, failed bot
    checks, auth-failure throttles, rate limits) per address prefix, route
    and reason
  - publishes Foghorn refused per publisher address prefix, protocol and
    reason, naming the tenant only when the stream key was valid

--check adds findings from a fixed rule table (signup bursts and shared
addresses, ingest right after signup, shared publishers, private, tunnel,
IPTV/restream and exec endpoints, heavy new tenants, API error ratios, NotFound/Forbidden runs
that look like ID enumeration, DVR and ingest failures, sign-in failure,
API rejection and refused-publish bursts, node enrollments and shared
hardware fingerprints). Rules only add findings; they never remove collected
data.

--write saves the snapshot as JSON; --diff <old.json> lists endpoints, nodes
and fingerprint bindings that are new or gone since that snapshot.

Needs a platform-operator login. The access is appended to the operator
account's private history before anything is read. Nothing is changed. Emails,
stream keys, token values, URL paths, query strings and credentials are never
printed; sign-in, API-rejection and refused-publish addresses are /24 or /48
prefixes.`,
		Example: `  frameworks admin signals --check
  frameworks admin signals --since 7d --top 20
  frameworks admin signals --write signals-before.json
  frameworks admin signals --diff signals-before.json --check
  frameworks admin signals --output json > signals.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			normalized, err := normalizeDuration(since)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			if opts.Since, err = time.ParseDuration(normalized); err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			src, jwt, cleanup, err := newLivePlatformSignalsSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			opts.JSON = output == "json"
			return runPlatformSignals(cmd.Context(), cmd.OutOrStdout(), src, jwt, opts)
		},
	}
	cmd.AddCommand(newAdminSignalsDenialsCmd())
	cmd.Flags().StringVar(&since, "since", "24h", "window (e.g. 6h, 24h, 7d; at most 90d)")
	cmd.Flags().IntVar(&opts.Top, "top", 10, "tenants shown per metric in the text output")
	cmd.Flags().BoolVar(&opts.Check, "check", false, "add findings from the abuse-signal rule table")
	cmd.Flags().StringVar(&opts.WritePath, "write", "", "write the snapshot as JSON to this file")
	cmd.Flags().StringVar(&opts.DiffPath, "diff", "", "compare with a snapshot written earlier by --write")
	return cmd
}

// livePlatformSignalsSource reuses the inspect source's Commodore and Bosun
// reads and dials Quartermaster and Periscope.
type livePlatformSignalsSource struct {
	*liveTenantInspectSource
}

func newLivePlatformSignalsSource(ctx context.Context) (livePlatformSignalsSource, string, func(), error) {
	inner, jwt, cleanup, err := newLiveTenantInspectSource(ctx)
	if err != nil {
		return livePlatformSignalsSource{}, "", nil, err
	}
	return livePlatformSignalsSource{inner}, jwt, cleanup, nil
}

func (s livePlatformSignalsSource) RecordSignalsRead(ctx context.Context) error {
	if err := s.commodore.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "platform-signals", TargetId: "platform"}); err != nil {
		return diagnosticAccessError("platform-signals", err)
	}
	return nil
}

func (s livePlatformSignalsSource) ListTenants(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error) {
	return s.quartermaster.ListTenants(ctx, page)
}

func (s livePlatformSignalsSource) PlatformSignals(ctx context.Context, req *periscopepb.GetPlatformSignalsRequest) (*periscopepb.GetPlatformSignalsResponse, error) {
	return s.periscope.GetPlatformSignals(ctx, req)
}

func (s livePlatformSignalsSource) ListNodes(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	return s.quartermaster.ListNodes(ctx, "", "", "", page)
}

func (s livePlatformSignalsSource) ListNodeFingerprints(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodeFingerprintsResponse, error) {
	return s.quartermaster.ListNodeFingerprints(ctx, "", false, page)
}

// runPlatformSignals collects every section it can. A section whose read fails
// is recorded in Errors and the command exits non-zero after printing the
// rest, so a partial read is never mistaken for a quiet platform.
func runPlatformSignals(ctx context.Context, w io.Writer, src platformSignalsSource, jwt string, opts platformSignalsOptions) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if opts.Since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	var previous *platformSignalsReport
	if opts.DiffPath != "" {
		var err error
		if previous, err = readSignalsSnapshot(opts.DiffPath); err != nil {
			return err
		}
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	until := now().UTC()
	since := until.Add(-opts.Since)
	operator := func() (context.Context, context.CancelFunc) { return adminRPCContext(ctx, jwt) }
	service := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 60*time.Second) }

	cctx, cancel := operator()
	err := src.RecordSignalsRead(cctx)
	cancel()
	if err != nil {
		return err
	}

	r := &platformSignalsReport{Version: signalsVersion, CollectedAt: until.Format(time.RFC3339), Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339)}
	var errMu sync.Mutex
	fail := func(format string, args ...any) {
		errMu.Lock()
		defer errMu.Unlock()
		r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
	}

	tenants := collectSignalsTenantList(ctx, src, jwt, fail)
	newTenants := collectSignalsSignupAccounts(operator, src, r, tenants, since, fail, nil)
	collectSignalsPeriscope(service, src, r, tenants, newTenants, since, until, fail)
	collectSignalsEndpoints(operator, src, r, tenants, fail)
	collectSignalsNodes(ctx, src, jwt, r, fail)
	normalizeSignalsReport(r)

	if opts.WritePath != "" {
		if err := writeSignalsSnapshot(opts.WritePath, *r); err != nil {
			return err
		}
	}
	if previous != nil {
		diff := diffSignals(*previous, *r)
		r.Diff = &diff
	}
	if opts.Check {
		r.Findings = evaluateSignalsRules(r, since)
	}

	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	} else {
		writePlatformSignalsText(w, r, opts)
	}
	if len(r.Errors) > 0 {
		return fmt.Errorf("platform signals incomplete: %s", strings.Join(r.Errors, "; "))
	}
	return nil
}

// collectSignalsTenantList reads every tenant; the signup, endpoint and usage
// sections all key on it.
func collectSignalsTenantList(ctx context.Context, src platformSignalsSource, jwt string, fail func(string, ...any)) []*quartermasterpb.Tenant {
	var tenants []*quartermasterpb.Tenant
	err := collectPages(ctx, jwt, func(cctx context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, err := src.ListTenants(cctx, page)
		if err != nil {
			return nil, err
		}
		tenants = append(tenants, resp.GetTenants()...)
		return resp.GetPagination(), nil
	})
	if err != nil {
		fail("list tenants: %v", err)
	}
	return tenants
}

// collectSignalsSignupAccounts reads the users of every tenant created in the
// window, oldest first, and returns those tenants.
func collectSignalsSignupAccounts(operator rpcContext, src platformSignalsSource, r *platformSignalsReport, tenants []*quartermasterpb.Tenant, since time.Time, fail func(string, ...any), observeUsers func(string, []*commodorepb.TenantUserEntry)) []*quartermasterpb.Tenant {
	var recent []*quartermasterpb.Tenant
	for _, t := range tenants {
		if t.GetCreatedAt() != nil && !t.GetCreatedAt().AsTime().Before(since) {
			recent = append(recent, t)
		}
	}
	slices.SortFunc(recent, func(a, b *quartermasterpb.Tenant) int {
		if c := a.GetCreatedAt().AsTime().Compare(b.GetCreatedAt().AsTime()); c != 0 {
			return c
		}
		return strings.Compare(a.GetId(), b.GetId())
	})
	hours := map[string]*signalsSignupHour{}
	for _, t := range recent {
		row := signalsSignup{TenantID: t.GetId(), Name: t.GetName(), CreatedAt: inspectTime(t.GetCreatedAt()), Active: t.GetIsActive(), SignupMethod: "unknown"}
		cctx, cancel := operator()
		users, err := src.ListTenantUsers(cctx, &commodorepb.AdminListTenantUsersRequest{TenantId: t.GetId(), Limit: operatorListPageSize})
		cancel()
		if err != nil {
			fail("%s users: %v", t.GetId(), err)
		} else {
			row.SignupMethod, row.Verified, _ = signupFromUsers(users.GetUsers())
			row.Users = len(users.GetUsers())
			if observeUsers != nil {
				observeUsers(row.TenantID, users.GetUsers())
			}
		}
		hour := t.GetCreatedAt().AsTime().UTC().Truncate(time.Hour).Format(time.RFC3339)
		h := hours[hour]
		if h == nil {
			h = &signalsSignupHour{Hour: hour}
			hours[hour] = h
		}
		switch row.SignupMethod {
		case "email":
			h.Email++
		case "wallet":
			h.Wallet++
		default:
			h.Unknown++
		}
		r.Signups.Tenants = append(r.Signups.Tenants, row)
	}
	for _, h := range hours {
		r.Signups.PerHour = append(r.Signups.PerHour, *h)
	}
	slices.SortFunc(r.Signups.PerHour, func(a, b signalsSignupHour) int { return strings.Compare(a.Hour, b.Hour) })
	return recent
}

func collectSignalsPeriscope(service rpcContext, src platformSignalsSource, r *platformSignalsReport, tenants, recent []*quartermasterpb.Tenant, since, until time.Time, fail func(string, ...any)) {
	ids := make([]string, 0, min(len(recent), signalsSignupTenantLimit))
	for _, t := range recent {
		if len(ids) == signalsSignupTenantLimit {
			r.Signups.ActivityTruncated = true
			break
		}
		ids = append(ids, t.GetId())
	}
	cctx, cancel := service()
	resp, err := src.PlatformSignals(cctx, &periscopepb.GetPlatformSignalsRequest{
		Since: timestamppb.New(since), Until: timestamppb.New(until), SignupTenantIds: ids, Limit: signalsPeriscopeLimit,
	})
	cancel()
	if err != nil {
		fail("read platform signals from Periscope: %v", err)
		return
	}

	byID := map[string]*quartermasterpb.Tenant{}
	for _, t := range tenants {
		byID[t.GetId()] = t
	}
	activity := map[string]*periscopepb.PlatformSignupActivity{}
	for _, a := range resp.GetSignups() {
		activity[a.GetTenantId()] = a
	}
	for i := range r.Signups.Tenants {
		row := &r.Signups.Tenants[i]
		a := activity[row.TenantID]
		if a == nil {
			continue
		}
		row.SignupIPBucket = a.GetIpBucket()
		row.FirstIngestAt = inspectTime(a.GetFirstIngestAt())
		row.IngestStarts = a.GetIngestStarts()
		row.IngestAddresses = a.GetSourceAddresses()
		row.IngestCountries = a.GetCountryCodes()
	}
	r.Signups.Clusters = signalsSignupClusters(r.Signups.Tenants)

	for _, t := range resp.GetTenants() {
		row := signalsTenant{TenantID: t.GetTenantId(), IngestSeconds: t.GetIngestSeconds(), EgressBytes: t.GetEgressBytes(),
			LivepeerSeconds: t.GetLivepeerSeconds(), LocalTranscodeSeconds: t.GetLocalTranscodeSeconds(),
			APIRequests: t.GetApiRequests(), APIErrors: t.GetApiErrors(), APIDurationMS: t.GetApiDurationMs(), APIComplexity: t.GetApiComplexity(),
			DVRFailures: t.GetDvrFailures(), AnomalousIngestSessions: t.GetAnomalousIngestSessions(),
			APINotFound: t.GetApiNotFound(), APIForbidden: t.GetApiForbidden(), APIInvalidArgument: t.GetApiInvalidArgument(), APIUnauthenticated: t.GetApiUnauthenticated()}
		if tenant := byID[row.TenantID]; tenant != nil {
			row.Name, row.CreatedAt = tenant.GetName(), inspectTime(tenant.GetCreatedAt())
		}
		r.Tenants = append(r.Tenants, row)
	}
	r.TenantsTruncated = resp.GetTenantsTruncated()
	for _, o := range resp.GetApiRefusalOperations() {
		r.APIRefusalOperations = append(r.APIRefusalOperations, signalsAPIRefusalOperation{TenantID: o.GetTenantId(), Operation: o.GetOperation(),
			NotFound: o.GetNotFound(), Forbidden: o.GetForbidden(), ActiveHours: o.GetActiveHours(), Callers: o.GetCallers()})
	}
	r.APIRefusalOperationsTruncated = resp.GetApiRefusalOperationsTruncated()
	for _, p := range resp.GetSharedPublishers() {
		r.SharedPublishers = append(r.SharedPublishers, signalsSharedPublisher{SourceAddress: p.GetSourceAddress(), TenantCount: p.GetTenantCount(),
			Tenants: p.GetTenantIds(), Starts: p.GetStarts(), Countries: p.GetCountryCodes()})
	}
	r.SharedPublishersTruncated = resp.GetSharedPublishersTruncated()
	for _, f := range resp.GetAuthFailures() {
		r.AuthFailures = append(r.AuthFailures, signalsAuthFailure{IPBucket: f.GetIpBucket(), Failures: f.GetFailures(), Accounts: f.GetAccounts(),
			Tenants: f.GetTenants(), Reasons: f.GetReasons(), LastAt: inspectTime(f.GetLastAt())})
	}
	r.AuthFailuresTruncated = resp.GetAuthFailuresTruncated()
	for _, b := range resp.GetApiAuthFailures() {
		r.APIAuthFailures = append(r.APIAuthFailures, signalsAPIAuthFailure{IPPrefix: b.GetIpPrefix(), Surface: b.GetSurface(), Reason: b.GetReason(),
			Failures: b.GetFailures(), FirstAt: inspectTime(b.GetFirstAt()), LastAt: inspectTime(b.GetLastAt())})
	}
	r.APIAuthFailuresTruncated = resp.GetApiAuthFailuresTruncated()
	for _, b := range resp.GetIngestRefusals() {
		tenants := b.GetTenantIds()
		if tenants == nil {
			tenants = []string{}
		}
		r.IngestRefusals = append(r.IngestRefusals, signalsIngestRefusal{IPPrefix: b.GetIpPrefix(), Protocol: b.GetProtocol(), Reason: b.GetReason(),
			Refusals: b.GetRefusals(), Tenants: tenants, FirstAt: inspectTime(b.GetFirstAt()), LastAt: inspectTime(b.GetLastAt())})
	}
	r.IngestRefusalsTruncated = resp.GetIngestRefusalsTruncated()
}

// signalsSignupClusters groups new tenants by signup address prefix, ingest
// address and ingest country, keeping values two or more tenants share.
func signalsSignupClusters(signups []signalsSignup) []signalsCluster {
	groups := map[[2]string][]string{}
	add := func(kind, value, tenant string) {
		if value == "" {
			return
		}
		key := [2]string{kind, value}
		if !slices.Contains(groups[key], tenant) {
			groups[key] = append(groups[key], tenant)
		}
	}
	for _, s := range signups {
		add("signup_ip_bucket", s.SignupIPBucket, s.TenantID)
		for _, a := range s.IngestAddresses {
			add("ingest_address", a, s.TenantID)
		}
		for _, c := range s.IngestCountries {
			add("ingest_country", c, s.TenantID)
		}
	}
	out := []signalsCluster{}
	for key, ids := range groups {
		if len(ids) >= 2 {
			out = append(out, signalsCluster{Kind: key[0], Value: key[1], Tenants: ids})
		}
	}
	slices.SortFunc(out, func(a, b signalsCluster) int {
		if len(a.Tenants) != len(b.Tenants) {
			return len(b.Tenants) - len(a.Tenants)
		}
		return strings.Compare(a.Kind+"\x00"+a.Value, b.Kind+"\x00"+b.Value)
	})
	return out
}

// collectSignalsEndpoints reads every tenant's sources, push targets and
// webhooks, signalsEndpointParallelism tenants at a time.
func collectSignalsEndpoints(operator rpcContext, src platformSignalsSource, r *platformSignalsReport, tenants []*quartermasterpb.Tenant, fail func(string, ...any)) {
	perTenant := make([][]signalsEndpoint, len(tenants))
	truncated := make([]bool, len(tenants))
	sem := make(chan struct{}, signalsEndpointParallelism)
	var wg sync.WaitGroup
	for i, t := range tenants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			id := t.GetId()
			cctx, cancel := operator()
			inv, err := src.GetTenantInventory(cctx, &commodorepb.AdminGetTenantInventoryRequest{TenantId: id})
			cancel()
			if err != nil {
				fail("%s sources and push targets: %v", id, err)
			} else {
				for _, e := range inv.GetEndpoints() {
					perTenant[i] = append(perTenant[i], signalsEndpoint{TenantID: id, inspectEndpoint: inspectEndpoint{Kind: e.GetKind(), ID: e.GetId(), StreamID: e.GetStreamId(),
						Scheme: e.GetScheme(), Host: e.GetHost(), Enabled: e.GetEnabled(), Status: e.GetStatus(), Platform: e.GetPlatform(),
						CreatedAt: inspectTime(e.GetCreatedAt()), LastUsedAt: inspectTime(e.GetLastUsedAt()), Unreadable: e.GetUnreadable()}})
				}
				truncated[i] = inv.GetEndpointsTruncated()
			}
			cctx, cancel = operator()
			hooks, err := src.DiagnoseWebhooks(cctx, id)
			cancel()
			if err != nil {
				fail("%s webhooks: %v", id, err)
				return
			}
			for _, item := range hooks.GetEndpoints() {
				ep := item.GetEndpoint()
				e := inspectEndpoint{Kind: "webhook", ID: ep.GetId(), Enabled: ep.GetStatus() == bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED,
					Status: ep.GetStatus().String(), CreatedAt: inspectTime(ep.GetCreatedAt()), LastUsedAt: inspectTime(ep.GetLastSuccessAt())}
				if scheme, host, ok := restream.SchemeHost(ep.GetUrl()); ok {
					e.Scheme, e.Host = scheme, host
				} else {
					e.Unreadable = "unparseable"
				}
				perTenant[i] = append(perTenant[i], signalsEndpoint{TenantID: id, inspectEndpoint: e})
			}
		}()
	}
	wg.Wait()
	for i, endpoints := range perTenant {
		r.Endpoints = append(r.Endpoints, endpoints...)
		if truncated[i] {
			r.EndpointsTruncated = append(r.EndpointsTruncated, tenants[i].GetId())
		}
	}
	slices.SortStableFunc(r.Endpoints, func(a, b signalsEndpoint) int { return strings.Compare(a.TenantID, b.TenantID) })
	slices.Sort(r.EndpointsTruncated)
}

func collectSignalsNodes(ctx context.Context, src platformSignalsSource, jwt string, r *platformSignalsReport, fail func(string, ...any)) {
	err := collectPages(ctx, "", func(cctx context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := src.ListNodes(cctx, page)
		if listErr != nil {
			return nil, listErr
		}
		for _, n := range resp.GetNodes() {
			r.Nodes = append(r.Nodes, signalsNode{NodeID: n.GetNodeId(), ClusterID: n.GetClusterId(), NodeType: n.GetNodeType(), Status: n.GetStatus(),
				EnrollmentOrigin: n.GetEnrollmentOrigin(), OwnerTenantID: n.GetOwnerTenantId(), ExternalIP: n.GetExternalIp(),
				CreatedAt: inspectTime(n.GetCreatedAt()), LastHeartbeat: inspectTime(n.GetLastHeartbeat())})
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		fail("list nodes: %v", err)
	}
	slices.SortFunc(r.Nodes, func(a, b signalsNode) int { return strings.Compare(a.NodeID, b.NodeID) })

	err = collectPages(ctx, jwt, func(cctx context.Context, page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := src.ListNodeFingerprints(cctx, page)
		if listErr != nil {
			return nil, listErr
		}
		for _, b := range resp.GetFingerprints() {
			r.Fingerprints = append(r.Fingerprints, signalsFingerprint{FingerprintID: b.GetFingerprintId(), NodeID: b.GetNodeId(), TenantID: b.GetTenantId(),
				ClusterID: b.GetClusterId(), MachineHash: shortFingerprintHash(b.GetFingerprintMachineSha256()), MacsHash: shortFingerprintHash(b.GetFingerprintMacsSha256()),
				MachineDuplicates: b.GetMachineDuplicateCount(), MacsDuplicates: b.GetMacsDuplicateCount(), HasIdentityKey: b.GetHasIdentityKey(),
				FirstSeen: inspectTime(b.GetFirstSeen()), LastSeen: inspectTime(b.GetLastSeen())})
		}
		return resp.GetPagination(), nil
	})
	if err != nil {
		fail("list node fingerprint bindings: %v", err)
	}
	slices.SortFunc(r.Fingerprints, func(a, b signalsFingerprint) int {
		return strings.Compare(a.NodeID+"\x00"+a.FingerprintID, b.NodeID+"\x00"+b.FingerprintID)
	})
}

func shortFingerprintHash(hash string) string {
	hash = strings.TrimSpace(hash)
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// normalizeSignalsReport turns nil lists into empty ones so the JSON shape
// does not depend on which sections were empty.
func normalizeSignalsReport(r *platformSignalsReport) {
	for i := range r.Signups.Tenants {
		if r.Signups.Tenants[i].IngestAddresses == nil {
			r.Signups.Tenants[i].IngestAddresses = []string{}
		}
		if r.Signups.Tenants[i].IngestCountries == nil {
			r.Signups.Tenants[i].IngestCountries = []string{}
		}
	}
	if r.Signups.Tenants == nil {
		r.Signups.Tenants = []signalsSignup{}
	}
	if r.Signups.PerHour == nil {
		r.Signups.PerHour = []signalsSignupHour{}
	}
	if r.Signups.Clusters == nil {
		r.Signups.Clusters = []signalsCluster{}
	}
	if r.Tenants == nil {
		r.Tenants = []signalsTenant{}
	}
	if r.SharedPublishers == nil {
		r.SharedPublishers = []signalsSharedPublisher{}
	}
	if r.Endpoints == nil {
		r.Endpoints = []signalsEndpoint{}
	}
	if r.Nodes == nil {
		r.Nodes = []signalsNode{}
	}
	if r.Fingerprints == nil {
		r.Fingerprints = []signalsFingerprint{}
	}
	if r.AuthFailures == nil {
		r.AuthFailures = []signalsAuthFailure{}
	}
	if r.APIAuthFailures == nil {
		r.APIAuthFailures = []signalsAPIAuthFailure{}
	}
	if r.IngestRefusals == nil {
		r.IngestRefusals = []signalsIngestRefusal{}
	}
}

func writeSignalsSnapshot(path string, report platformSignalsReport) error {
	report.Findings, report.Diff = nil, nil
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

func readSignalsSnapshot(path string) (*platformSignalsReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	var report platformSignalsReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("parse snapshot %s: %w", path, err)
	}
	if report.Version != signalsVersion {
		return nil, fmt.Errorf("snapshot %s has format version %d; this CLI reads version %d", path, report.Version, signalsVersion)
	}
	return &report, nil
}

// signalsDiff lists what changed since an earlier snapshot. A section that
// could not be read in either snapshot compares as empty, so an incomplete
// run also reports Errors.
type signalsDiff struct {
	PreviousCollectedAt string   `json:"previous_collected_at"`
	NewEndpoints        []string `json:"new_endpoints"`
	GoneEndpoints       []string `json:"gone_endpoints"`
	NewNodes            []string `json:"new_nodes"`
	GoneNodes           []string `json:"gone_nodes"`
	NewFingerprints     []string `json:"new_fingerprints"`
	GoneFingerprints    []string `json:"gone_fingerprints"`
}

func diffSignals(previous, current platformSignalsReport) signalsDiff {
	endpoints := func(r platformSignalsReport) []string {
		var keys []string
		for _, e := range r.Endpoints {
			keys = append(keys, e.key())
		}
		return keys
	}
	nodes := func(r platformSignalsReport) []string {
		var keys []string
		for _, n := range r.Nodes {
			keys = append(keys, n.key())
		}
		return keys
	}
	bindings := func(r platformSignalsReport) []string {
		var keys []string
		for _, f := range r.Fingerprints {
			keys = append(keys, f.key())
		}
		return keys
	}
	orEmpty := func(keys []string) []string {
		if keys == nil {
			return []string{}
		}
		return keys
	}
	return signalsDiff{
		PreviousCollectedAt: previous.CollectedAt,
		NewEndpoints:        orEmpty(newKeys(endpoints(previous), endpoints(current))),
		GoneEndpoints:       orEmpty(newKeys(endpoints(current), endpoints(previous))),
		NewNodes:            orEmpty(newKeys(nodes(previous), nodes(current))),
		GoneNodes:           orEmpty(newKeys(nodes(current), nodes(previous))),
		NewFingerprints:     orEmpty(newKeys(bindings(previous), bindings(current))),
		GoneFingerprints:    orEmpty(newKeys(bindings(current), bindings(previous))),
	}
}
