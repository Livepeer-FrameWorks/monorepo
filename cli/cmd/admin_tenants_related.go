package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Fact kinds by the service that owns them.
var (
	accountFactKinds = []string{"sign_in_address", "wallet", "email_mailbox", "email_domain", "restream_host"}
	addressFactKinds = []string{"signup_network", "publisher_address"}
)

type accountFactSource interface {
	AdminRecordDiagnosticRead(context.Context, *commodorepb.AdminRecordDiagnosticReadRequest) error
	AdminListSharedAccountFacts(context.Context, *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error)
}

type addressFactSource interface {
	ListSharedAddressFacts(context.Context, *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error)
}

type relatedFact struct {
	Kind         string   `json:"kind"`
	Value        string   `json:"value"`
	OtherTenants int64    `json:"other_tenants"` // Every other tenant with the fact.
	TenantIDs    []string `json:"tenant_ids"`
	Truncated    bool     `json:"truncated"`
}

type relatedTenant struct {
	TenantID string `json:"tenant_id"`
	// Shared names the facts as "kind value", fewest other tenants first.
	Shared []string `json:"shared"`
}

type relatedTenantsReport struct {
	TenantID string        `json:"tenant_id"`
	Facts    []relatedFact `json:"facts"` // Fewest other tenants first.
	// Tenants holds the listed tenants only; Truncated tells whether a fact has more.
	Tenants         []relatedTenant `json:"tenants"`
	Truncated       bool            `json:"truncated"`
	TruncatedKinds  []string        `json:"truncated_kinds,omitempty"`
	UnreadableHosts int32           `json:"unreadable_restream_hosts,omitempty"`
	Errors          []string        `json:"errors,omitempty"`
}

func newAdminTenantsRelatedCmd() *cobra.Command {
	request := &commonpb.ListSharedTenantFactsRequest{}
	var since string
	cmd := &cobra.Command{
		Use:   "related <tenant-id>",
		Short: "List the tenants that share an address, wallet, mailbox or restream host with a tenant",
		Long: `List the tenants that share an address, wallet, mailbox or restream host with a tenant.

Facts compared:
  signup_network     /24 (IPv4) or /48 (IPv6) of the first recorded sign-up or sign-in
  sign_in_address    address of a stored session
  publisher_address  address that published to a stream, within the last 90 days or --since
  wallet             linked wallet address
  email_mailbox      mailbox, ignoring +tags and Gmail dots
  email_domain       mail domain
  restream_host      host of a saved push target; the path and key are never shown

Each fact shows how many other tenants share it, rarest first. A fact many
tenants share, such as a public mail provider or a large streaming platform, says
little about any of them. The command lists facts and changes nothing. The read
is audited.

To page through one fact, pass --kind, --value and --after.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request.TenantId = args[0]
			if err := prepareRelatedRequest(request, since, time.Now()); err != nil {
				return err
			}
			source, jwt, cleanup, err := newLiveTenantRecentSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runTenantsRelated(cmd.Context(), cmd.OutOrStdout(), source.commodore, source.periscope, jwt, request, output == "json")
		},
	}
	cmd.Flags().StringSliceVar(&request.Kinds, "kind", nil, "only these facts (repeatable; default all)")
	cmd.Flags().StringVar(&request.Value, "value", "", "only this value; needs one --kind")
	cmd.Flags().StringVar(&request.AfterTenantId, "after", "", "continue a fact's tenants after this tenant ID; needs --kind and --value")
	cmd.Flags().Int32Var(&request.Limit, "limit", 20, "tenant IDs per fact, at most 500")
	cmd.Flags().StringVar(&since, "since", "", "publisher address window such as 24h or 7d (default and longest 90d)")
	return cmd
}

func prepareRelatedRequest(request *commonpb.ListSharedTenantFactsRequest, since string, now time.Time) error {
	if err := validateUUID(request.GetTenantId()); err != nil {
		return err
	}
	for _, kind := range request.GetKinds() {
		if !slices.Contains(accountFactKinds, kind) && !slices.Contains(addressFactKinds, kind) {
			return fmt.Errorf("--kind must be among %s", strings.Join(slices.Concat(addressFactKinds, accountFactKinds), ", "))
		}
	}
	if request.GetValue() != "" && len(request.GetKinds()) != 1 {
		return fmt.Errorf("--value needs exactly one --kind")
	}
	if request.GetAfterTenantId() != "" {
		if request.GetValue() == "" {
			return fmt.Errorf("--after needs --kind and --value")
		}
		if err := validateUUID(request.GetAfterTenantId()); err != nil {
			return fmt.Errorf("--after: %w", err)
		}
	}
	if request.GetLimit() < 1 || request.GetLimit() > 500 {
		return fmt.Errorf("--limit must be between 1 and 500")
	}
	if since == "" {
		return nil
	}
	duration, err := normalizeDuration(since)
	if err != nil {
		return fmt.Errorf("--since: %w", err)
	}
	window, err := time.ParseDuration(duration)
	if err != nil || window <= 0 || window > 90*24*time.Hour {
		return fmt.Errorf("--since must be a positive duration of at most 90d")
	}
	request.Since = timestamppb.New(now.Add(-window))
	return nil
}

// runTenantsRelated records the read, then asks each service for the facts it
// owns. When one service fails, the other's facts are still printed and the
// command exits non-zero, so a partial read never looks like no relation.
func runTenantsRelated(ctx context.Context, w io.Writer, accounts accountFactSource, addresses addressFactSource, jwt string, request *commonpb.ListSharedTenantFactsRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	auditCtx, cancel := adminRPCContext(ctx, jwt)
	err := accounts.AdminRecordDiagnosticRead(auditCtx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-related", TargetId: request.GetTenantId()})
	cancel()
	if err != nil {
		return diagnosticAccessError("tenant-related", err)
	}

	report := relatedTenantsReport{TenantID: request.GetTenantId(), Facts: []relatedFact{}, Tenants: []relatedTenant{}}
	read := func(service string, owned []string, list func(context.Context, *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error)) {
		kinds := owned
		if len(request.GetKinds()) > 0 {
			kinds = nil
			for _, kind := range request.GetKinds() {
				if slices.Contains(owned, kind) {
					kinds = append(kinds, kind)
				}
			}
		}
		if len(kinds) == 0 {
			return
		}
		callCtx, cancelCall := adminRPCContextTimeout(ctx, jwt, 60*time.Second)
		defer cancelCall()
		response, readErr := list(callCtx, &commonpb.ListSharedTenantFactsRequest{
			TenantId: request.GetTenantId(), Kinds: kinds, Value: request.GetValue(), AfterTenantId: request.GetAfterTenantId(),
			Limit: request.GetLimit(), Since: request.GetSince(),
		})
		if readErr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s (%s): %v", service, strings.Join(kinds, ", "), readErr))
			return
		}
		for _, fact := range response.GetFacts() {
			report.Facts = append(report.Facts, relatedFact{
				Kind: fact.GetKind(), Value: fact.GetValue(), OtherTenants: fact.GetOtherTenants(),
				TenantIDs: append([]string{}, fact.GetTenantIds()...), Truncated: fact.GetTenantIdsTruncated(),
			})
			report.Truncated = report.Truncated || fact.GetTenantIdsTruncated()
		}
		report.TruncatedKinds = append(report.TruncatedKinds, response.GetTruncatedKinds()...)
		report.UnreadableHosts += response.GetUnreadableValues()
	}
	read("periscope", addressFactKinds, addresses.ListSharedAddressFacts)
	read("commodore", accountFactKinds, accounts.AdminListSharedAccountFacts)
	report.Truncated = report.Truncated || len(report.TruncatedKinds) > 0
	slices.SortStableFunc(report.Facts, func(a, b relatedFact) int { return cmp.Compare(a.OtherTenants, b.OtherTenants) })
	report.Tenants = append(report.Tenants, tenantsByFact(report.Facts)...)

	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else if err := writeRelatedTenants(w, report); err != nil {
		return err
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("related tenants incomplete: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

// tenantsByFact lists each tenant once with the facts it shares, in the order
// of facts, so a tenant sharing the rarest fact comes first.
func tenantsByFact(facts []relatedFact) []relatedTenant {
	var tenants []relatedTenant
	index := map[string]int{}
	for _, fact := range facts {
		for _, id := range fact.TenantIDs {
			at, seen := index[id]
			if !seen {
				at = len(tenants)
				index[id] = at
				tenants = append(tenants, relatedTenant{TenantID: id})
			}
			tenants[at].Shared = append(tenants[at].Shared, fact.Kind+" "+fact.Value)
		}
	}
	return tenants
}

func writeRelatedTenants(w io.Writer, report relatedTenantsReport) error {
	ux.Heading(w, "Facts tenant "+report.TenantID+" shares with other tenants")
	if len(report.Facts) == 0 {
		fmt.Fprintln(w, "None found.")
	} else {
		tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "FACT\tVALUE\tOTHER TENANTS\tLISTED")
		for _, fact := range report.Facts {
			listed := fmt.Sprintf("%d", len(fact.TenantIDs))
			if fact.Truncated {
				listed += " (truncated)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", fact.Kind, fact.Value, fact.OtherTenants, listed)
		}
		_, _ = fmt.Fprintln(tw, "\nTENANT\tSHARES")
		for _, tenant := range report.Tenants {
			_, _ = fmt.Fprintf(tw, "%s\t%s\n", tenant.TenantID, strings.Join(tenant.Shared, ", "))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	for _, fact := range report.Facts {
		if fact.Truncated && len(fact.TenantIDs) > 0 {
			fmt.Fprintf(w, "truncated: continue with --kind %s --value %s --after %s\n", fact.Kind, fact.Value, fact.TenantIDs[len(fact.TenantIDs)-1])
		}
	}
	for _, kind := range report.TruncatedKinds {
		fmt.Fprintf(w, "truncated: %s has more values than one read covers\n", kind)
	}
	if report.UnreadableHosts > 0 {
		fmt.Fprintf(w, "%d restream destinations could not be read and are not compared\n", report.UnreadableHosts)
	}
	for _, e := range report.Errors {
		fmt.Fprintf(w, "incomplete: %s\n", e)
	}
	return nil
}
