package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// publisherAddressWindow is how far back suspend --block reads a tenant's
// publisher addresses.
const publisherAddressWindow = 30 * 24 * time.Hour

type blocklistClient interface {
	AdminAddBlocklistEntry(context.Context, *commodorepb.AdminAddBlocklistEntryRequest) (*commodorepb.AdminAddBlocklistEntryResponse, error)
	AdminListBlocklistEntries(context.Context, *commodorepb.AdminListBlocklistEntriesRequest) (*commodorepb.AdminListBlocklistEntriesResponse, error)
	AdminRemoveBlocklistEntry(context.Context, *commodorepb.AdminRemoveBlocklistEntryRequest) (*commodorepb.AdminRemoveBlocklistEntryResponse, error)
}

func newAdminBlocklistCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "blocklist",
		Short: "Manage the platform blocklist",
		Long: `Manage the platform blocklist.

Entry types and where they are enforced:
  publisher_cidr    Foghorn refuses publishes from the network (a single address is a /32 or /128).
  signup_cidr       Commodore refuses new accounts, email and wallet, from the network.
  email             Commodore refuses sign-up and email linking for the mailbox; +tags and Gmail dots match.
  email_domain      Commodore refuses sign-up for the domain and its subdomains.
  wallet_address    Commodore refuses wallet sign-in, sign-up, linking and the wallet's API tokens.
  card_fingerprint  Stored for Purser's card checks through the IsBlocked client call.
  target_host       Commodore refuses push targets and pull sources on the host or its subdomains;
                    Foghorn fails saved ones at dispatch.
  referrer_host     Foghorn refuses playback to viewers whose Referer or Origin is on the host or its
                    subdomains.

Changes reach Foghorn within 15 seconds. Every change is audited.`,
	}
	cmd.AddCommand(newAdminBlocklistAddCmd(), newAdminBlocklistListCmd(), newAdminBlocklistRemoveCmd(), newAdminBlocklistPreviewCmd(), newAdminSignupListCmd())
	return cmd
}

func newAdminBlocklistAddCmd() *cobra.Command {
	var entryType, value, reason, expires, sourceTenant string
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add or replace a blocklist entry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			request, err := blocklistAddRequest(entryType, value, reason, expires, sourceTenant, time.Now())
			if err != nil {
				return err
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runBlocklistAdd(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, request, output == "json")
		},
	}
	cmd.Flags().StringVar(&entryType, "type", "", "entry type: "+blocklistTypeNames()+" (required)")
	cmd.Flags().StringVar(&value, "value", "", "address, network, host, mailbox, domain, wallet or card fingerprint (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded with the entry and in the audit (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 72h or 30d; empty never expires")
	cmd.Flags().StringVar(&sourceTenant, "source-tenant", "", "tenant UUID the value was taken from")
	return cmd
}

func blocklistTypeNames() string {
	names := make([]string, 0, len(blocklist.Types))
	for _, t := range blocklist.Types {
		names = append(names, string(t))
	}
	return strings.Join(names, ", ")
}

func blocklistAddRequest(entryType, value, reason, expires, sourceTenant string, now time.Time) (*commodorepb.AdminAddBlocklistEntryRequest, error) {
	parsedType, err := blocklist.ParseType(entryType)
	if err != nil {
		return nil, fmt.Errorf("--type: %w", err)
	}
	normalized, err := blocklist.Normalize(parsedType, value)
	if err != nil {
		return nil, fmt.Errorf("--value: %w", err)
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--reason is required")
	}
	request := &commodorepb.AdminAddBlocklistEntryRequest{EntryType: string(parsedType), Value: normalized, Reason: reason}
	if strings.TrimSpace(expires) != "" {
		duration, normErr := normalizeDuration(strings.TrimSpace(expires))
		if normErr != nil {
			return nil, fmt.Errorf("--expires: %w", normErr)
		}
		lifetime, parseErr := time.ParseDuration(duration)
		if parseErr != nil || lifetime <= 0 {
			return nil, fmt.Errorf("--expires must be a positive duration")
		}
		request.ExpiresAt = timestamppb.New(now.Add(lifetime))
	}
	if strings.TrimSpace(sourceTenant) != "" {
		if err := validateUUID(sourceTenant); err != nil {
			return nil, fmt.Errorf("--source-tenant: %w", err)
		}
		request.SourceTenantId = strings.TrimSpace(sourceTenant)
	}
	return request, nil
}

func runBlocklistAdd(ctx context.Context, w io.Writer, client blocklistClient, jwt string, request *commodorepb.AdminAddBlocklistEntryRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminAddBlocklistEntry(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	entry := response.GetEntry()
	if response.GetCreated() {
		ux.Success(w, fmt.Sprintf("Blocked %s %s (entry %s)", entry.GetEntryType(), entry.GetValue(), entry.GetId()))
	} else {
		ux.Success(w, fmt.Sprintf("Replaced the reason and expiry of %s %s (entry %s)", entry.GetEntryType(), entry.GetValue(), entry.GetId()))
	}
	return nil
}

func newAdminBlocklistListCmd() *cobra.Command {
	request := &commodorepb.AdminListBlocklistEntriesRequest{}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List blocklist entries, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if request.EntryType != "" {
				if _, err := blocklist.ParseType(request.EntryType); err != nil {
					return fmt.Errorf("--type: %w", err)
				}
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runBlocklistList(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, request, output == "json")
		},
	}
	cmd.Flags().StringVar(&request.EntryType, "type", "", "only this entry type")
	cmd.Flags().BoolVar(&request.IncludeExpired, "include-expired", false, "also list expired entries")
	cmd.Flags().Int32Var(&request.Limit, "limit", 100, "page size (1..500)")
	cmd.Flags().StringVar(&request.Before, "before", "", "next_cursor of the preceding page")
	return cmd
}

func runBlocklistList(ctx context.Context, w io.Writer, client blocklistClient, jwt string, request *commodorepb.AdminListBlocklistEntriesRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminListBlocklistEntries(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	if len(response.GetEntries()) == 0 {
		fmt.Fprintln(w, "No blocklist entries.")
		return nil
	}
	writeBlocklistEntries(w, response.GetEntries())
	if response.GetHasMore() {
		fmt.Fprintf(w, "\nMore entries: --before %s\n", response.GetNextCursor())
	}
	return nil
}

func writeBlocklistEntries(w io.Writer, entries []*commodorepb.BlocklistEntry) {
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tTYPE\tVALUE\tHITS\tLAST HIT\tEXPIRES\tSOURCE TENANT\tBY\tREASON")
	for _, entry := range entries {
		expires := "never"
		if entry.GetExpiresAt() != nil {
			expires = entry.GetExpiresAt().AsTime().UTC().Format(time.RFC3339)
		}
		source := entry.GetSourceTenantId()
		if source == "" {
			source = "-"
		}
		lastHit := "-"
		if entry.GetLastHitAt() != nil {
			lastHit = entry.GetLastHitAt().AsTime().UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n", entry.GetId(), entry.GetEntryType(), entry.GetValue(), entry.GetHitCount(), lastHit, expires, source, entry.GetCreatedBy(), entry.GetReason())
	}
	_ = tw.Flush()
}

func newAdminBlocklistRemoveCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "remove <entry-id>",
		Short: "Remove a blocklist entry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUUID(args[0]); err != nil {
				return err
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
				return err
			}
			callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
			defer cancel()
			response, err := client.AdminRemoveBlocklistEntry(callCtx, &commodorepb.AdminRemoveBlocklistEntryRequest{Id: args[0], Reason: reason})
			if err != nil {
				return err
			}
			if output == "json" {
				return writeProtoJSON(cmd.OutOrStdout(), response)
			}
			ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Removed %s %s", response.GetEntry().GetEntryType(), response.GetEntry().GetValue()))
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	return cmd
}

type tenantBlockClient interface {
	AdminBlockTenantIdentifiers(context.Context, *commodorepb.AdminBlockTenantIdentifiersRequest) (*commodorepb.AdminBlockTenantIdentifiersResponse, error)
}

type cardFingerprintSource interface {
	AdminListTenantCardFingerprints(context.Context, *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error)
}

type ingestSessionSource interface {
	ListTenantIngestSessions(context.Context, *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error)
}

// tenantPublisherAddresses returns the distinct publisher addresses Periscope
// recorded for the tenant's ingest starts since the given time.
func tenantPublisherAddresses(ctx context.Context, sessions ingestSessionSource, jwt, tenantID string, since time.Time) ([]string, bool, error) {
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := sessions.ListTenantIngestSessions(callCtx, &periscopepb.ListTenantIngestSessionsRequest{
		TenantId: tenantID, Since: timestamppb.New(since), Limit: 5000,
	})
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	addresses := []string{}
	for _, start := range response.GetStarts() {
		address := strings.TrimSpace(start.GetSourceAddress())
		if address == "" || seen[address] {
			continue
		}
		seen[address] = true
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	return addresses, response.GetStartsTruncated(), nil
}

// runTenantBlockIdentifiers blocks a tenant's wallets, mailboxes, recent
// publisher addresses and the cards that verified it, and prints every entry.
func runTenantBlockIdentifiers(ctx context.Context, w io.Writer, client tenantBlockClient, sessions ingestSessionSource, cards cardFingerprintSource, jwt, tenantID, reason string, now time.Time, jsonOutput bool) error {
	addresses, truncated, err := tenantPublisherAddresses(ctx, sessions, jwt, tenantID, now.Add(-publisherAddressWindow))
	if err != nil {
		return fmt.Errorf("read the tenant's publisher addresses from Periscope: %w", err)
	}
	cardCtx, cardCancel := adminRPCContext(ctx, jwt)
	fingerprints, err := cards.AdminListTenantCardFingerprints(cardCtx, &purserpb.AdminListTenantCardFingerprintsRequest{TenantId: tenantID})
	cardCancel()
	if err != nil {
		return fmt.Errorf("read the tenant's verified cards from Purser: %w", err)
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminBlockTenantIdentifiers(callCtx, &commodorepb.AdminBlockTenantIdentifiersRequest{
		TenantId: tenantID, Reason: reason, PublisherAddresses: addresses, CardFingerprints: fingerprints.GetCardFingerprints(),
	})
	if err != nil {
		return fmt.Errorf("block the tenant's identifiers: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	if len(response.GetAdded()) == 0 {
		fmt.Fprintln(w, "No new blocklist entries.")
	} else {
		ux.Heading(w, fmt.Sprintf("Added %d blocklist entries", len(response.GetAdded())))
		writeBlocklistEntries(w, response.GetAdded())
	}
	if len(response.GetExisting()) > 0 {
		fmt.Fprintf(w, "\n%d identifiers were already blocked.\n", len(response.GetExisting()))
	}
	for _, skipped := range response.GetSkipped() {
		ux.Warn(w, "Skipped "+skipped)
	}
	if truncated {
		ux.Warn(w, "Periscope truncated the tenant's ingest starts; older publisher addresses were not read")
	}
	return nil
}

type streamModerationClient interface {
	AdminStopStream(context.Context, *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error)
	AdminBlockStream(context.Context, *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error)
	AdminUnblockStream(context.Context, *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error)
}

func newAdminStreamsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "streams", Short: "Inspect, stop and block any tenant's stream"}
	cmd.AddCommand(
		newAdminStreamModerationCmd("stop", "Disconnect the stream's current publisher; it may reconnect"),
		newAdminStreamModerationCmd("block", "Refuse every publish and playback of the stream and disconnect its publisher"),
		newAdminStreamModerationCmd("unblock", "Lift an operator block"),
		newAdminStreamsInspectCmd(),
	)
	return cmd
}

func newAdminStreamModerationCmd(action, short string) *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   action + " <stream-id|playback-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runStreamModeration(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, action, args[0], reason, output == "json")
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the private operator audit (required)")
	return cmd
}

func runStreamModeration(ctx context.Context, w io.Writer, client streamModerationClient, jwt, action, stream, reason string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	request := &commodorepb.AdminStreamModerationRequest{Stream: strings.TrimSpace(stream), Reason: reason}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	var (
		response *commodorepb.AdminStreamModerationResponse
		err      error
	)
	switch action {
	case "stop":
		response, err = client.AdminStopStream(callCtx, request)
	case "block":
		response, err = client.AdminBlockStream(callCtx, request)
	case "unblock":
		response, err = client.AdminUnblockStream(callCtx, request)
	default:
		return fmt.Errorf("unknown stream action %q", action)
	}
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	subject := fmt.Sprintf("stream %s (tenant %s, playback %s)", response.GetStreamId(), response.GetTenantId(), response.GetPlaybackId())
	switch {
	case action == "block" && response.GetChanged():
		ux.Success(w, "Blocked "+subject)
	case action == "block":
		ux.Warn(w, "Already blocked: "+subject)
	case action == "unblock" && response.GetChanged():
		ux.Success(w, "Unblocked "+subject)
	case action == "unblock":
		ux.Warn(w, "Was not blocked: "+subject)
	}
	switch {
	case response.GetIngestStopRequested():
		ux.Success(w, "Disconnect queued for the publisher or pull input")
	case action != "unblock":
		fmt.Fprintln(w, "No connected or recently ended push publisher, and no pull input, to disconnect.")
	}
	return nil
}

type streamInspectSource interface {
	AdminInspectStream(context.Context, *commodorepb.AdminInspectStreamRequest) (*commodorepb.AdminInspectStreamResponse, error)
}

type streamStatusSource interface {
	GetStreamsStatus(ctx context.Context, tenantID string, streamIDs []string) (*periscopepb.StreamsStatusResponse, error)
	ListTenantIngestSessions(context.Context, *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error)
}

func newAdminStreamsInspectCmd() *cobra.Command {
	var since time.Duration
	cmd := &cobra.Command{
		Use:   "inspect <stream-id|playback-id>",
		Short: "Show a stream's tenant, state, recent publishers, viewers and thumbnails",
		Long: `Show a stream's tenant, moderation state, recent ingest sessions with the
publisher address, current and peak viewers, and links to its thumbnails.

The thumbnail links carry an operator grant that is valid for 15 minutes, so
they open even while Chandler withholds the stream's thumbnails from the
public.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			ps, _, psCleanup, err := periscopeGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer psCleanup()
			defer func() { _ = ps.Close() }()
			return runStreamInspect(cmd.Context(), cmd.OutOrStdout(), client, ps, cfg.Auth.JWT, args[0], time.Now().Add(-since), output == "json")
		},
	}
	cmd.Flags().DurationVar(&since, "since", 7*24*time.Hour, "how far back to list ingest sessions")
	return cmd
}

// streamInspectReport is the JSON form of streams inspect.
type streamInspectReport struct {
	Stream   *commodorepb.AdminInspectStreamResponse `json:"stream"`
	Status   *periscopepb.StreamStatusResponse       `json:"status,omitempty"`
	Sessions []*periscopepb.TenantIngestStart        `json:"sessions"`
	Errors   []string                                `json:"errors,omitempty"`
}

func runStreamInspect(ctx context.Context, w io.Writer, client streamInspectSource, ps streamStatusSource, jwt, stream string, since time.Time, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	inspected, err := client.AdminInspectStream(callCtx, &commodorepb.AdminInspectStreamRequest{Stream: strings.TrimSpace(stream)})
	if err != nil {
		return err
	}
	report := streamInspectReport{Stream: inspected, Sessions: []*periscopepb.TenantIngestStart{}}
	statusCtx, statusCancel := adminRPCContext(ctx, jwt)
	statuses, statusErr := ps.GetStreamsStatus(statusCtx, inspected.GetTenantId(), []string{inspected.GetStreamId()})
	statusCancel()
	if statusErr != nil {
		report.Errors = append(report.Errors, "viewer status: "+statusErr.Error())
	} else if found := statuses.GetStatuses()[inspected.GetStreamId()]; found != nil {
		report.Status = found
	}
	sessionCtx, sessionCancel := adminRPCContext(ctx, jwt)
	sessions, sessionErr := ps.ListTenantIngestSessions(sessionCtx, &periscopepb.ListTenantIngestSessionsRequest{
		TenantId: inspected.GetTenantId(), Since: timestamppb.New(since), Limit: 500,
	})
	sessionCancel()
	if sessionErr != nil {
		report.Errors = append(report.Errors, "ingest sessions: "+sessionErr.Error())
	} else {
		for _, start := range sessions.GetStarts() {
			if start.GetStreamId() == inspected.GetStreamId() {
				report.Sessions = append(report.Sessions, start)
			}
		}
	}
	if jsonOutput {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			return err
		}
	} else {
		writeStreamInspect(w, report)
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("stream inspect read %d section(s) incompletely", len(report.Errors))
	}
	return nil
}

func writeStreamInspect(w io.Writer, report streamInspectReport) {
	s := report.Stream
	ux.Heading(w, fmt.Sprintf("Stream %s", s.GetStreamId()))
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	row := func(label, value string) {
		if value == "" {
			value = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\n", label, value)
	}
	row("Tenant", s.GetTenantId())
	row("User", s.GetUserId())
	row("Title", ux.Text(s.GetTitle()))
	row("Playback ID", s.GetPlaybackId())
	row("Internal name", s.GetInternalName())
	row("Ingest mode", s.GetIngestMode())
	row("Active ingest cluster", s.GetActiveIngestClusterId())
	row("Last ingest cluster", s.GetLastIngestClusterId())
	row("Tenant suspended", fmt.Sprintf("%t", s.GetTenantSuspended()))
	if s.GetBlocked() {
		row("Blocked", fmt.Sprintf("since %s by %s: %s", inspectTime(s.GetBlockedAt()), s.GetBlockedBy(), s.GetBlockReason()))
	} else {
		row("Blocked", "no")
	}
	if status := report.Status; status != nil {
		row("State", status.GetStatus())
		row("Viewers now", fmt.Sprintf("%d", status.GetCurrentViewers()))
		row("Peak viewers", fmt.Sprintf("%d", status.GetPeakViewers()))
		row("Total views", fmt.Sprintf("%d", status.GetTotalViews()))
	}
	row("Poster", s.GetPosterUrl())
	row("Sprite", s.GetSpriteJpgUrl())
	row("Sprite cues", s.GetSpriteVttUrl())
	if s.GetThumbnailUrlsExpireAt() != nil {
		row("Thumbnail links expire", inspectTime(s.GetThumbnailUrlsExpireAt()))
	}
	_ = tw.Flush()

	fmt.Fprintln(w)
	if len(report.Sessions) == 0 {
		fmt.Fprintln(w, "No ingest sessions in the window.")
	} else {
		ux.Heading(w, fmt.Sprintf("Recent ingest sessions (%d)", len(report.Sessions)))
		sessions := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(sessions, "STARTED\tPUBLISHER\tCOUNTRY\tPROTOCOL\tCLUSTER\tNODE")
		for _, start := range report.Sessions {
			_, _ = fmt.Fprintf(sessions, "%s\t%s\t%s\t%s\t%s\t%s\n", inspectTime(start.GetStartedAt()), dashIfEmpty(start.GetSourceAddress()),
				dashIfEmpty(start.GetCountryCode()), dashIfEmpty(start.GetProtocol()), dashIfEmpty(start.GetClusterId()), dashIfEmpty(start.GetNodeId()))
		}
		_ = sessions.Flush()
	}
	for _, failure := range report.Errors {
		ux.Warn(w, "Not read: "+failure)
	}
}
