package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// supportTenantSource is every read `support tenant` makes. Each one is an
// existing operator RPC of the service that owns the data.
type supportTenantSource interface {
	LookupUserByEmail(context.Context, string) (*commodorepb.AdminLookupUserByEmailResponse, error)
	RecordSupportRead(context.Context, string) error
	GetTenant(context.Context, string) (*quartermasterpb.GetTenantResponse, error)
	GetSubscription(context.Context, string) (*purserpb.GetSubscriptionResponse, error)
	GetBillingTier(context.Context, string) (*purserpb.BillingTier, error)
	ListTenantStreams(context.Context, *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error)
	Manifest(context.Context) (*inventory.Manifest, error)
	DiagnoseStream(context.Context, string, *foghornpb.DiagnoseStreamRequest) (*foghornpb.DiagnoseStreamResponse, error)
	DiagnosePlayback(context.Context, string, *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error)
}

type supportTenantOptions struct {
	Since    time.Duration
	Sessions int    // Ended sessions shown per stream.
	Service  string // Manifest Foghorn entry; empty selects it from each stream's recorded cluster.
	JSON     bool
	Now      func() time.Time
	// SectionTimeout bounds each section as a whole: the access record, the
	// identity, the stream listing, all ingest ledgers together, and all
	// viewer-failure reads together. Zero means supportSectionTimeout.
	SectionTimeout time.Duration
	Progress       io.Writer // Receives a line before each slow section; nil prints none.
}

const (
	supportSectionTimeout = 30 * time.Second
	// supportLedgerReads is how many ingest ledgers are read at once, so a
	// tenant with many streams finishes inside one section deadline without
	// one Foghorn query per stream in flight.
	supportLedgerReads = 4
)

type supportSession struct {
	ID        string `json:"id"`
	NodeID    string `json:"node_id"`
	ClusterID string `json:"cluster_id"`
	StartedAt string `json:"started_at"`
	EndedAt   string `json:"ended_at,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type supportStream struct {
	StreamID        string           `json:"stream_id"`
	InternalName    string           `json:"internal_name"`
	Title           string           `json:"title"`
	PlaybackID      string           `json:"playback_id"`
	IngestMode      string           `json:"ingest_mode"`
	State           string           `json:"state"` // live, starting, offline or unknown.
	ActiveClusterID string           `json:"active_cluster_id,omitempty"`
	LastClusterID   string           `json:"last_cluster_id,omitempty"`
	ClaimNodeID     string           `json:"claim_node_id,omitempty"`
	ClaimRenewedAt  string           `json:"claim_renewed_at,omitempty"`
	CurrentSession  *supportSession  `json:"current_session,omitempty"`
	RecentEnded     []supportSession `json:"recent_ended_sessions"`
	SessionCount    int64            `json:"session_count"`
	Error           string           `json:"error,omitempty"`
	ledgerRead      bool
}

type supportViewerFailure struct {
	Stream string `json:"stream"` // Internal name of the tenant's stream.
	Edge   string `json:"edge"`
	Kind   string `json:"kind"` // refusal, denial, use_grant or unavailable.
	Reason string `json:"reason"`
	Kid    string `json:"kid,omitempty"`
	Count  int64  `json:"count"`
	Last   string `json:"last,omitempty"`
	order  int
}

type supportTenantReport struct {
	TenantID           string                 `json:"tenant_id"`
	ResolvedFrom       string                 `json:"resolved_from,omitempty"`
	Name               string                 `json:"name"`
	DeploymentTier     string                 `json:"deployment_tier"`
	BillingTier        string                 `json:"billing_tier"`
	BillingTierDisplay string                 `json:"billing_tier_display,omitempty"`
	SubscriptionStatus string                 `json:"subscription_status"`
	BillingModel       string                 `json:"billing_model"`
	Streams            []supportStream        `json:"streams"`
	ViewerFailuresFrom string                 `json:"viewer_failures_since"`
	ViewerFailures     []supportViewerFailure `json:"viewer_failures"`
	Errors             []string               `json:"errors,omitempty"`
}

func newSupportCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "support", Short: "Read-only customer support views for platform operators"}
	cmd.AddCommand(newSupportTenantCmd())
	return cmd
}

func newSupportTenantCmd() *cobra.Command {
	opts := supportTenantOptions{}
	cmd := &cobra.Command{
		Use:   "tenant <tenant-id | account-email>",
		Short: "Show a tenant's streams, ingest sessions and viewer failures",
		Long: `Read one tenant's identity and billing tier, each stream's ingest state with its
current and recently ended ingest sessions (with end reasons such as node_lost),
and the viewer refusals and denials Foghorn counted for those streams.

Needs a platform-operator login. The access is appended to the operator account's
private history before anything is read. Nothing is changed. Stream keys,
credentials and other users' emails are never printed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, _, err := parseSupportTarget(args[0]); err != nil {
				return err
			}
			cfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
				return err
			}
			resolver := controlplane.NewResolver(cfg)
			defer resolver.Close()
			c, _, cCleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cCleanup()
			defer func() { _ = c.Close() }()
			qm, _, qmCleanup, err := qmGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer qmCleanup()
			defer func() { _ = qm.Close() }()
			p, _, pCleanup, err := purserGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer pCleanup()
			defer func() { _ = p.Close() }()
			src := &liveSupportSource{
				liveStreamDiagnosisSource: &liveStreamDiagnosisSource{liveDVRDiagnosisSource: &liveDVRDiagnosisSource{ctxCfg: cfg, resolver: resolver}, resolve: c.DiagnoseStream},
				commodore:                 c, quartermaster: qm, purser: p,
			}
			defer src.Close()
			opts.JSON = output == "json"
			opts.Progress = cmd.ErrOrStderr()
			return runSupportTenant(cmd.Context(), cmd.OutOrStdout(), src, cfg.Auth.JWT, args[0], opts)
		},
	}
	cmd.Flags().DurationVar(&opts.Since, "since", 24*time.Hour, "viewer-failure window (Foghorn keeps 24h, in memory, since its last start)")
	cmd.Flags().IntVar(&opts.Sessions, "sessions", 5, "ended ingest sessions shown per stream (Foghorn returns up to 20)")
	cmd.Flags().StringVar(&opts.Service, "service", "", "manifest Foghorn service entry to query (default: from each stream's recorded cluster)")
	cmd.Flags().DurationVar(&opts.SectionTimeout, "section-timeout", supportSectionTimeout, "deadline of each section (identity, stream list, all ingest ledgers, all viewer failures); what is unread by then is reported as unknown")
	return cmd
}

// liveSupportSource keeps one Foghorn connection per manifest entry for the
// whole command, shared by the concurrent ledger reads. A connection that
// cannot be made is remembered, so the remaining streams of that entry fail
// at once instead of each waiting for its own dial.
type liveSupportSource struct {
	*liveStreamDiagnosisSource
	commodore     *commodore.GRPCClient
	quartermaster *qmclient.GRPCClient
	purser        *purserclient.GRPCClient

	mu       sync.Mutex
	foghorns map[string]*fhclient.GRPCClient
	dialErrs map[string]error
}

func (s *liveSupportSource) foghorn(ctx context.Context, entry string) (*fhclient.GRPCClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.foghorns[entry]; ok {
		return c, nil
	}
	if err, ok := s.dialErrs[entry]; ok {
		return nil, err
	}
	c, err := s.foghornClient(ctx, entry)
	if err != nil {
		if ctx.Err() == nil {
			if s.dialErrs == nil {
				s.dialErrs = map[string]error{}
			}
			s.dialErrs[entry] = err
		}
		return nil, err
	}
	if s.foghorns == nil {
		s.foghorns = map[string]*fhclient.GRPCClient{}
	}
	s.foghorns[entry] = c
	return c, nil
}

func (s *liveSupportSource) DiagnoseStream(ctx context.Context, entry string, req *foghornpb.DiagnoseStreamRequest) (*foghornpb.DiagnoseStreamResponse, error) {
	fh, err := s.foghorn(ctx, entry)
	if err != nil {
		return nil, err
	}
	return fh.DiagnoseStream(ctx, req)
}

func (s *liveSupportSource) DiagnosePlayback(ctx context.Context, entry string, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	fh, err := s.foghorn(ctx, entry)
	if err != nil {
		return nil, err
	}
	return fh.DiagnosePlayback(ctx, req)
}

func (s *liveSupportSource) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.foghorns {
		_ = c.Close()
	}
	s.foghorns = nil
}

func (s *liveSupportSource) LookupUserByEmail(ctx context.Context, email string) (*commodorepb.AdminLookupUserByEmailResponse, error) {
	return s.commodore.AdminLookupUserByEmail(ctx, email)
}

func (s *liveSupportSource) RecordSupportRead(ctx context.Context, tenantID string) error {
	if err := s.commodore.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "support", TargetId: tenantID}); err != nil {
		return diagnosticAccessError("support", err)
	}
	return nil
}

func (s *liveSupportSource) GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error) {
	return s.quartermaster.GetTenant(ctx, tenantID)
}

func (s *liveSupportSource) GetSubscription(ctx context.Context, tenantID string) (*purserpb.GetSubscriptionResponse, error) {
	return s.purser.GetSubscription(ctx, tenantID)
}

func (s *liveSupportSource) GetBillingTier(ctx context.Context, tierID string) (*purserpb.BillingTier, error) {
	return s.purser.GetBillingTier(ctx, tierID)
}

func (s *liveSupportSource) ListTenantStreams(ctx context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	return s.commodore.AdminListTenantStreams(ctx, req)
}

// parseSupportTarget accepts a tenant UUID or an account email. The email is
// returned exactly as typed so it is the only email the output repeats.
func parseSupportTarget(target string) (tenantID, email string, err error) {
	target = strings.TrimSpace(target)
	if strings.Contains(target, "@") {
		local, domain, _ := strings.Cut(target, "@")
		if local == "" || domain == "" {
			return "", "", fmt.Errorf("%q is not an email address", target)
		}
		return "", target, nil
	}
	id, parseErr := uuid.Parse(target)
	if parseErr != nil {
		return "", "", fmt.Errorf("expected a tenant UUID or an account email, got %q", target)
	}
	return id.String(), "", nil
}

func runSupportTenant(ctx context.Context, w io.Writer, src supportTenantSource, jwt, target string, opts supportTenantOptions) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	tenantID, email, err := parseSupportTarget(target)
	if err != nil {
		return err
	}
	if opts.Since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	if opts.Sessions < 0 {
		return fmt.Errorf("--sessions must not be negative")
	}
	if opts.SectionTimeout < 0 {
		return fmt.Errorf("--section-timeout must be positive")
	}
	if opts.SectionTimeout == 0 {
		opts.SectionTimeout = supportSectionTimeout
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	section := func() (context.Context, context.CancelFunc) {
		return adminRPCContextTimeout(ctx, jwt, opts.SectionTimeout)
	}
	progress := func(format string, args ...any) {
		if opts.Progress != nil {
			_, _ = fmt.Fprintf(opts.Progress, format+"\n", args...)
		}
	}
	if email != "" {
		cctx, cancel := section()
		user, lookupErr := src.LookupUserByEmail(cctx, email)
		cancel()
		if lookupErr != nil {
			return fmt.Errorf("resolve %s: %w", email, lookupErr)
		}
		id, parseErr := uuid.Parse(user.GetTenantId())
		if parseErr != nil {
			return fmt.Errorf("resolve %s: Commodore returned no tenant", email)
		}
		tenantID = id.String()
	}
	cctx, cancel := section()
	err = src.RecordSupportRead(cctx, tenantID)
	cancel()
	if err != nil {
		return err
	}

	report := &supportTenantReport{TenantID: tenantID, ResolvedFrom: email}
	fail := func(format string, args ...any) string {
		msg := fmt.Sprintf(format, args...)
		report.Errors = append(report.Errors, msg)
		return msg
	}
	cctx, cancel = section()
	readSupportTenantIdentity(cctx, src, report, fail)
	cancel()
	if !opts.JSON {
		writeSupportIdentityText(w, report)
	}

	cctx, cancel = section()
	streams, listErr := listSupportStreams(cctx, src, tenantID)
	if listErr != nil {
		fail("list streams: %v", listErr)
	}
	manifest, manifestErr := src.Manifest(cctx)
	cancel()
	if manifestErr != nil {
		fail("load manifest: %v", manifestErr)
	}
	report.Streams = readSupportStreams(ctx, jwt, src, manifest, manifestErr, tenantID, streams, opts, progress, fail)
	if !opts.JSON {
		writeSupportStreamsText(w, report, listErr)
	}

	from := now().Add(-opts.Since)
	report.ViewerFailuresFrom = from.UTC().Format(time.RFC3339)
	var playbackLines []string
	if len(streams) > 0 && manifestErr == nil {
		report.ViewerFailures, playbackLines = readSupportViewerFailures(ctx, jwt, src, manifest, streams, from, opts, progress, fail)
	}
	if report.Streams == nil {
		report.Streams = []supportStream{}
	}
	if report.ViewerFailures == nil {
		report.ViewerFailures = []supportViewerFailure{}
	}

	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else if len(report.Streams) > 0 {
		writeSupportViewerFailuresText(w, report, playbackLines)
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("support read incomplete: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

// readSupportTenantIdentity copies only the tenant's name and tiers into the
// report; the Quartermaster tenant and Purser subscription also hold
// connection strings and billing contacts that are never printed.
func readSupportTenantIdentity(ctx context.Context, src supportTenantSource, report *supportTenantReport, fail func(string, ...any) string) {
	tenant, err := src.GetTenant(ctx, report.TenantID)
	if err != nil {
		fail("read tenant: %v", err)
	} else {
		report.Name = tenant.GetTenant().GetName()
		report.DeploymentTier = tenant.GetTenant().GetDeploymentTier()
	}
	sub, err := src.GetSubscription(ctx, report.TenantID)
	switch {
	case err != nil:
		fail("read subscription: %v", err)
		return
	case sub.GetSubscription() == nil:
		report.SubscriptionStatus = "none"
		return
	}
	report.SubscriptionStatus = sub.GetSubscription().GetStatus()
	report.BillingModel = sub.GetSubscription().GetBillingModel()
	tierID := sub.GetSubscription().GetTierId()
	if tierID == "" {
		return
	}
	tier, err := src.GetBillingTier(ctx, tierID)
	if err != nil {
		report.BillingTier = tierID
		fail("read billing tier %s: %v", tierID, err)
		return
	}
	report.BillingTier = tier.GetTierName()
	report.BillingTierDisplay = tier.GetDisplayName()
}

// listSupportStreams walks every page of the tenant's streams.
func listSupportStreams(ctx context.Context, src supportTenantSource, tenantID string) ([]*commodorepb.TenantStreamEntry, error) {
	var streams []*commodorepb.TenantStreamEntry
	after := ""
	for {
		page, err := src.ListTenantStreams(ctx, &commodorepb.AdminListTenantStreamsRequest{TenantId: tenantID, Limit: operatorListPageSize, AfterStreamId: after})
		if err != nil {
			return streams, err
		}
		streams = append(streams, page.GetStreams()...)
		if !page.GetHasMore() {
			return streams, nil
		}
		if len(page.GetStreams()) == 0 {
			return streams, fmt.Errorf("listing reported more streams after %q but returned none", after)
		}
		next := page.GetStreams()[len(page.GetStreams())-1].GetStreamId()
		if next <= after {
			return streams, fmt.Errorf("listing did not advance past stream %q", after)
		}
		after = next
	}
}

// readSupportStreams reads every stream's ingest ledger under one section
// deadline, a few at a time. A stream whose read had not started when the
// deadline passed is reported as unread rather than asked.
func readSupportStreams(ctx context.Context, jwt string, src supportTenantSource, manifest *inventory.Manifest, manifestErr error, tenantID string, streams []*commodorepb.TenantStreamEntry, opts supportTenantOptions, progress func(string, ...any), fail func(string, ...any) string) []supportStream {
	out := make([]supportStream, len(streams))
	if len(streams) == 0 {
		return out
	}
	progress("Reading the ingest ledgers of %d stream(s), at most %s...", len(streams), opts.SectionTimeout)
	sctx, cancel := adminRPCContextTimeout(ctx, jwt, opts.SectionTimeout)
	defer cancel()
	sctx = fhclient.WithOperatorBearer(sctx, jwt)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(supportLedgerReads, len(streams)) {
		wg.Go(func() {
			for i := range next {
				out[i] = readSupportStream(sctx, src, manifest, manifestErr, tenantID, streams[i], opts)
			}
		})
	}
	for i := range streams {
		next <- i
	}
	close(next)
	wg.Wait()

	unread, first := 0, ""
	for _, s := range out {
		if s.Error == "" {
			continue
		}
		if unread == 0 {
			first = s.InternalName + ": " + s.Error
		}
		unread++
	}
	if unread > 0 {
		fail("%d of %d ingest ledgers not read (first %s)", unread, len(streams), first)
	}
	return out
}

// readSupportStream reads the ingest-session ledger of the Foghorn cell that
// recorded the stream's ingest. A stream with no recorded cluster never
// ingested, so there is no ledger to read.
func readSupportStream(ctx context.Context, src supportTenantSource, manifest *inventory.Manifest, manifestErr error, tenantID string, entry *commodorepb.TenantStreamEntry, opts supportTenantOptions) supportStream {
	out := supportStream{
		StreamID: entry.GetStreamId(), InternalName: entry.GetInternalName(), Title: entry.GetTitle(),
		PlaybackID: entry.GetPlaybackId(), IngestMode: entry.GetIngestMode(),
		ActiveClusterID: entry.GetActiveClusterId(), LastClusterID: entry.GetLastClusterId(),
		ClaimNodeID: entry.GetNodeId(), ClaimRenewedAt: entry.GetClaimUpdatedAt(), RecentEnded: []supportSession{},
	}
	cluster := entry.GetActiveClusterId()
	if cluster == "" {
		cluster = entry.GetLastClusterId()
	}
	if cluster == "" {
		out.State = "offline"
		return out
	}
	unknown := func(err error) supportStream {
		out.State = "unknown"
		out.Error = err.Error()
		return out
	}
	if manifestErr != nil {
		return unknown(manifestErr)
	}
	if ctx.Err() != nil {
		return unknown(fmt.Errorf("not read: the %s ingest-ledger section deadline passed first", opts.SectionTimeout))
	}
	service := opts.Service
	if manifest != nil {
		resolved, err := foghornEntryForDVR(manifest, cluster, opts.Service)
		if err != nil {
			return unknown(err)
		}
		service = resolved
	}
	runtime, err := src.DiagnoseStream(ctx, service, &foghornpb.DiagnoseStreamRequest{TenantId: tenantID, StreamId: entry.GetStreamId(), InternalName: entry.GetInternalName()})
	if err != nil {
		return unknown(err)
	}
	out.ledgerRead = true
	out.SessionCount = runtime.GetSessionCount()
	out.State = "offline"
	for _, s := range runtime.GetSessions() {
		session := supportSession{ID: s.GetId(), NodeID: s.GetNodeId(), ClusterID: s.GetClusterId(), StartedAt: s.GetStartedAt(), EndedAt: s.GetEndedAt(), Reason: s.GetEndedReason()}
		if s.GetEndedAt() == "" {
			if out.CurrentSession == nil {
				current := session
				out.CurrentSession = &current
				out.State = "live"
				if s.GetProjectionState() == "pending" {
					out.State = "starting"
				}
			}
			continue
		}
		if len(out.RecentEnded) < opts.Sessions {
			out.RecentEnded = append(out.RecentEnded, session)
		}
	}
	return out
}

// readSupportViewerFailures asks Foghorn for the playback answers of the
// tenant's stream names only. An empty name list would read every tenant's
// streams, so callers skip a tenant without streams, and counts for names
// that are not the tenant's are dropped. Every Foghorn entry is asked at
// once under one section deadline.
func readSupportViewerFailures(ctx context.Context, jwt string, src supportTenantSource, manifest *inventory.Manifest, streams []*commodorepb.TenantStreamEntry, from time.Time, opts supportTenantOptions, progress func(string, ...any), fail func(string, ...any) string) ([]supportViewerFailure, []string) {
	var names []string
	byName := map[string]int{}
	for i, s := range streams {
		for _, name := range []string{s.GetInternalName(), s.GetPlaybackId()} {
			key := strings.ToLower(name)
			if name == "" || slices.Contains(names, name) {
				continue
			}
			names = append(names, name)
			byName[key] = i
		}
	}
	entries := foghornEntries(manifest)
	if manifest == nil {
		entries = []string{opts.Service}
	} else if opts.Service != "" {
		entry, err := foghornEntryForDVR(manifest, "", opts.Service)
		if err != nil {
			fail("viewer failures: %v", err)
			return nil, []string{"unavailable: " + err.Error()}
		}
		entries = []string{entry}
	}
	progress("Reading viewer failures from %d Foghorn entr(ies), at most %s...", len(entries), opts.SectionTimeout)
	sctx, cancel := adminRPCContextTimeout(ctx, jwt, opts.SectionTimeout)
	defer cancel()
	sctx = fhclient.WithOperatorBearer(sctx, jwt)
	req := &foghornpb.DiagnosePlaybackRequest{StreamNames: names, Since: timestamppb.New(from)}
	type answer struct {
		resp *foghornpb.DiagnosePlaybackResponse
		err  error
	}
	answers := make([]answer, len(entries))
	var wg sync.WaitGroup
	for i, entry := range entries {
		wg.Go(func() {
			resp, err := src.DiagnosePlayback(sctx, entry, req)
			answers[i] = answer{resp, err}
		})
	}
	wg.Wait()

	type key struct {
		stream                  int
		edge, kind, reason, kid string
	}
	sums := map[key]*supportViewerFailure{}
	var lines []string
	for i, entry := range entries {
		resp, err := answers[i].resp, answers[i].err
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s unavailable: %v", foghornEntryLabel(entry), err))
			fail("viewer failures on %s: %v", foghornEntryLabel(entry), err)
			continue
		}
		for _, e := range resp.GetReplicaErrors() {
			lines = append(lines, fmt.Sprintf("%s replica %s not read: %s", foghornEntryLabel(entry), e.GetReplica(), e.GetError()))
			fail("viewer failures on %s replica %s: %s", foghornEntryLabel(entry), e.GetReplica(), e.GetError())
		}
		for _, c := range resp.GetCounts() {
			idx, ok := byName[strings.ToLower(c.GetStream())]
			if !ok {
				_, base, cut := strings.Cut(c.GetStream(), "+")
				if idx, ok = byName[strings.ToLower(base)]; !cut || !ok {
					continue
				}
			}
			k := key{idx, c.GetNodeId(), c.GetKind(), c.GetReason(), c.GetKid()}
			sum := sums[k]
			if sum == nil {
				sum = &supportViewerFailure{Stream: streams[idx].GetInternalName(), Edge: c.GetNodeId(), Kind: c.GetKind(), Reason: c.GetReason(), Kid: c.GetKid(), order: idx}
				sums[k] = sum
			}
			sum.Count += c.GetCount()
			if c.GetLast() != nil {
				if last := c.GetLast().AsTime().UTC().Format(time.RFC3339); last > sum.Last {
					sum.Last = last
				}
			}
		}
	}
	out := make([]supportViewerFailure, 0, len(sums))
	for _, v := range sums {
		out = append(out, *v)
	}
	slices.SortFunc(out, func(a, b supportViewerFailure) int {
		if a.order != b.order {
			return a.order - b.order
		}
		return strings.Compare(a.Edge+"\x00"+a.Kind+"\x00"+a.Reason+"\x00"+a.Kid, b.Edge+"\x00"+b.Kind+"\x00"+b.Reason+"\x00"+b.Kid)
	})
	return out, lines
}

// The text report is written one section at a time, as each is read.
func writeSupportIdentityText(w io.Writer, r *supportTenantReport) {
	name := r.Name
	if name == "" {
		name = r.TenantID
	}
	_, _ = fmt.Fprintf(w, "Tenant %s\n  tenant_id=%s", name, r.TenantID)
	if r.ResolvedFrom != "" {
		_, _ = fmt.Fprintf(w, " resolved_from=%s", r.ResolvedFrom)
	}
	tier := dashIfEmpty(r.BillingTier)
	if r.BillingTierDisplay != "" {
		tier += " (" + r.BillingTierDisplay + ")"
	}
	_, _ = fmt.Fprintf(w, "\n  deployment_tier=%s billing_tier=%s subscription=%s billing_model=%s\n",
		dashIfEmpty(r.DeploymentTier), tier, dashIfEmpty(r.SubscriptionStatus), dashIfEmpty(r.BillingModel))
}

func writeSupportStreamsText(w io.Writer, r *supportTenantReport, listErr error) {
	_, _ = fmt.Fprintf(w, "\nStreams (%d)\n", len(r.Streams))
	if listErr != nil {
		_, _ = fmt.Fprintf(w, "  listing incomplete: %v\n", listErr)
	} else if len(r.Streams) == 0 {
		_, _ = fmt.Fprintln(w, "  none")
	}
	for _, s := range r.Streams {
		_, _ = fmt.Fprintf(w, "  %s %q stream_id=%s playback_id=%s ingest=%s\n", s.InternalName, s.Title, s.StreamID, s.PlaybackID, s.IngestMode)
		switch {
		case s.Error != "":
			_, _ = fmt.Fprintf(w, "    state=unknown (ingest ledger unavailable: %s)\n", s.Error)
		case s.CurrentSession != nil:
			c := s.CurrentSession
			_, _ = fmt.Fprintf(w, "    state=%s session=%s node=%s cluster=%s started=%s\n", s.State, c.ID, dashIfEmpty(c.NodeID), dashIfEmpty(c.ClusterID), c.StartedAt)
		case s.LastClusterID == "" && s.ActiveClusterID == "":
			_, _ = fmt.Fprintln(w, "    state=offline (no ingest recorded)")
		default:
			_, _ = fmt.Fprintf(w, "    state=offline last_cluster=%s\n", dashIfEmpty(s.LastClusterID))
		}
		if s.ActiveClusterID != "" {
			_, _ = fmt.Fprintf(w, "    claim cluster=%s node=%s renewed=%s (lease observation)\n", s.ActiveClusterID, dashIfEmpty(s.ClaimNodeID), dashIfEmpty(s.ClaimRenewedAt))
		}
		if !s.ledgerRead {
			continue
		}
		if len(s.RecentEnded) == 0 {
			_, _ = fmt.Fprintln(w, "    recent ended sessions: none")
			continue
		}
		_, _ = fmt.Fprintf(w, "    recent ended sessions (%d of %d recorded):\n", len(s.RecentEnded), s.SessionCount)
		for _, e := range s.RecentEnded {
			_, _ = fmt.Fprintf(w, "      ended=%s reason=%s node=%s cluster=%s session=%s\n", e.EndedAt, dashIfEmpty(e.Reason), dashIfEmpty(e.NodeID), dashIfEmpty(e.ClusterID), e.ID)
		}
	}
}

func writeSupportViewerFailuresText(w io.Writer, r *supportTenantReport, playbackLines []string) {
	_, _ = fmt.Fprintf(w, "\nViewer failures since %s (Foghorn counts in memory per replica, kept 24h)\n", r.ViewerFailuresFrom)
	for _, line := range playbackLines {
		_, _ = fmt.Fprintf(w, "  %s\n", line)
	}
	if len(r.ViewerFailures) == 0 && len(playbackLines) == 0 {
		_, _ = fmt.Fprintln(w, "  none recorded")
	}
	for _, f := range r.ViewerFailures {
		kid := ""
		if f.Kid != "" {
			kid = " kid=" + f.Kid
		}
		_, _ = fmt.Fprintf(w, "  %s edge=%s %s reason=%s%s count=%d last=%s\n", f.Stream, dashIfEmpty(f.Edge), f.Kind, dashIfEmpty(f.Reason), kid, f.Count, dashIfEmpty(f.Last))
	}
}
