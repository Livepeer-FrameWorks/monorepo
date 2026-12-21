package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"frameworks/cli/internal/ux"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
)

const (
	// blockPreviewMaxTenants bounds the tenants a preview reads payments of.
	blockPreviewMaxTenants = 5000
	blockPreviewPage       = 1000
	// blockPreviewPrinted bounds the tenant IDs of the text output.
	blockPreviewPrinted = 20
)

type accountBlockPreviewer interface {
	AdminPreviewAccountBlock(context.Context, *commodorepb.AdminPreviewAccountBlockRequest) (*commodorepb.AdminPreviewAccountBlockResponse, error)
}

type signupNetworkPreviewer interface {
	PreviewSignupNetworks(context.Context, *periscopepb.PreviewSignupNetworksRequest) (*periscopepb.PreviewSignupNetworksResponse, error)
}

type paidTenantSource interface {
	AdminListPaidTenants(context.Context, *purserpb.AdminListPaidTenantsRequest) (*purserpb.AdminListPaidTenantsResponse, error)
}

type blockPreviewMatch struct {
	Tenants     int64 `json:"tenants"`
	PaidTenants int   `json:"paid_tenants"` // A lower bound when TenantIDs is truncated.
	// TenantIDs are the matches whose payments were read.
	TenantIDs     []string `json:"tenant_ids"`
	PaidTenantIDs []string `json:"paid_tenant_ids"`
	Truncated     bool     `json:"truncated"`
}

type blockPreviewReport struct {
	EntryType string            `json:"entry_type"`
	Value     string            `json:"value,omitempty"`
	Networks  int               `json:"networks,omitempty"`
	Matches   blockPreviewMatch `json:"matches"`
	// Possible is set for networks only. Sign-ups are recorded as a /24 or /48,
	// so a narrower network may or may not hold these.
	Possible *blockPreviewMatch `json:"possible,omitempty"`
	// RecordedTenants is how many tenants have a sign-up network to compare.
	RecordedTenants int64 `json:"recorded_tenants,omitempty"`
}

func newAdminBlocklistPreviewCmd() *cobra.Command {
	var entryType, value string
	cmd := &cobra.Command{
		Use:   "preview",
		Short: "Count the existing tenants an entry would match, before adding it",
		Long: `Count the existing tenants an entry would match, before adding it.

Shows how many existing tenants match and how many of them ever paid. It changes
nothing. Supported types: signup_cidr, email, email_domain and wallet_address.

A signup_cidr or email_domain entry only refuses new accounts; the count tells
how many tenants came from the same place before.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			parsedType, normalized, err := blockPreviewValue(entryType, value)
			if err != nil {
				return err
			}
			return withBlockPreviewSource(cmd, func(source *liveTenantInspectSource, jwt string) error {
				if parsedType == blocklist.SignupCIDR {
					return runNetworkPreview(cmd.Context(), cmd.OutOrStdout(), source.periscope, source.purser, jwt, string(parsedType), normalized, []string{normalized}, output == "json")
				}
				return runAccountBlockPreview(cmd.Context(), cmd.OutOrStdout(), source.commodore, source.purser, jwt, string(parsedType), normalized, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&entryType, "type", "", "signup_cidr, email, email_domain or wallet_address (required)")
	cmd.Flags().StringVar(&value, "value", "", "value to preview (required)")
	return cmd
}

func blockPreviewValue(entryType, value string) (blocklist.Type, string, error) {
	parsedType, err := blocklist.ParseType(entryType)
	if err != nil {
		return "", "", fmt.Errorf("--type: %w", err)
	}
	if !slices.Contains([]blocklist.Type{blocklist.SignupCIDR, blocklist.Email, blocklist.EmailDomain, blocklist.WalletAddress}, parsedType) {
		return "", "", fmt.Errorf("--type: %s entries do not match accounts; preview supports signup_cidr, email, email_domain and wallet_address", parsedType)
	}
	normalized, err := blocklist.Normalize(parsedType, value)
	if err != nil {
		return "", "", fmt.Errorf("--value: %w", err)
	}
	return parsedType, normalized, nil
}

func newSignupListPreviewCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "preview",
		Short: "Count the existing tenants that signed up from the networks in a file",
		Long: `Count the existing tenants that signed up from the networks in a file.

Shows how many existing tenants match and how many of them ever paid. It changes
nothing. The file has the format of 'signup-list set'.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in, closeFile, err := openInputFile(cmd, file)
			if err != nil {
				return err
			}
			defer closeFile()
			networks, err := readNetworks(in)
			if err != nil {
				return err
			}
			return withBlockPreviewSource(cmd, func(source *liveTenantInspectSource, jwt string) error {
				return runNetworkPreview(cmd.Context(), cmd.OutOrStdout(), source.periscope, source.purser, jwt, "signup_list", "", networks, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "file with one address or network per line, or - (required)")
	return cmd
}

func withBlockPreviewSource(cmd *cobra.Command, run func(source *liveTenantInspectSource, jwt string) error) error {
	source, jwt, cleanup, err := newLiveTenantInspectSource(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	return run(source, jwt)
}

func runAccountBlockPreview(ctx context.Context, w io.Writer, accounts accountBlockPreviewer, payments paidTenantSource, jwt, entryType, value string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	report := blockPreviewReport{EntryType: entryType, Value: value}
	var ids []string
	for more, after := true, ""; more && len(ids) < blockPreviewMaxTenants; {
		callCtx, cancel := adminRPCContext(ctx, jwt)
		page, err := accounts.AdminPreviewAccountBlock(callCtx, &commodorepb.AdminPreviewAccountBlockRequest{EntryType: entryType, Value: value, AfterTenantId: after, Limit: blockPreviewPage})
		cancel()
		if err != nil {
			return err
		}
		report.Matches.Tenants = page.GetTenantCount()
		ids = append(ids, page.GetTenantIds()...)
		if more = page.GetHasMore() && len(page.GetTenantIds()) > 0; more {
			after = ids[len(ids)-1]
		}
	}
	if err := report.Matches.readPayments(ctx, payments, jwt, ids); err != nil {
		return err
	}
	return writeBlockPreview(w, report, jsonOutput)
}

func runNetworkPreview(ctx context.Context, w io.Writer, networks signupNetworkPreviewer, payments paidTenantSource, jwt, entryType, value string, prefixes []string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContextTimeout(ctx, jwt, 60*time.Second)
	defer cancel()
	response, err := networks.PreviewSignupNetworks(callCtx, &periscopepb.PreviewSignupNetworksRequest{Networks: prefixes, Limit: blockPreviewMaxTenants})
	if err != nil {
		return err
	}
	report := blockPreviewReport{
		EntryType: entryType, Value: value, Networks: len(prefixes), RecordedTenants: response.GetRecordedTenants(),
		Matches: blockPreviewMatch{Tenants: response.GetCoveredTenants()}, Possible: &blockPreviewMatch{Tenants: response.GetPossibleTenants()},
	}
	if err := report.Matches.readPayments(ctx, payments, jwt, response.GetCoveredTenantIds()); err != nil {
		return err
	}
	if err := report.Possible.readPayments(ctx, payments, jwt, response.GetPossibleTenantIds()); err != nil {
		return err
	}
	return writeBlockPreview(w, report, jsonOutput)
}

// readPayments asks which of the listed tenants ever paid.
func (m *blockPreviewMatch) readPayments(ctx context.Context, payments paidTenantSource, jwt string, ids []string) error {
	m.TenantIDs, m.PaidTenantIDs = append([]string{}, ids...), []string{}
	m.Truncated = int64(len(ids)) < m.Tenants
	for chunk := range slices.Chunk(ids, blockPreviewPage) {
		callCtx, cancel := adminRPCContext(ctx, jwt)
		response, err := payments.AdminListPaidTenants(callCtx, &purserpb.AdminListPaidTenantsRequest{TenantIds: chunk})
		cancel()
		if err != nil {
			return fmt.Errorf("read which matching tenants paid: %w", err)
		}
		m.PaidTenantIDs = append(m.PaidTenantIDs, response.GetPaidTenantIds()...)
	}
	m.PaidTenants = len(m.PaidTenantIDs)
	return nil
}

func writeBlockPreview(w io.Writer, report blockPreviewReport, jsonOutput bool) error {
	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	subject := report.EntryType + " " + report.Value
	if report.Value == "" {
		subject = fmt.Sprintf("%d networks", report.Networks)
	}
	ux.Heading(w, "Existing tenants matching "+subject)
	writeBlockPreviewMatch(w, "Match", report.Matches)
	if report.Possible != nil {
		writeBlockPreviewMatch(w, "May match", *report.Possible)
		fmt.Fprintf(w, "Compared with the recorded sign-up network of %d tenants. Only its /24 (IPv4) or /48 (IPv6) is kept, so\n\"may match\" lists tenants whose recorded network merely contains a narrower one.\n", report.RecordedTenants)
	}
	fmt.Fprintln(w, "Nothing was changed.")
	return nil
}

func writeBlockPreviewMatch(w io.Writer, label string, match blockPreviewMatch) {
	paid := fmt.Sprintf("%d ever paid", match.PaidTenants)
	if match.Truncated {
		paid = fmt.Sprintf("at least %d ever paid (truncated: payments read for the first %d)", match.PaidTenants, len(match.TenantIDs))
	}
	fmt.Fprintf(w, "%s: %d tenants, %s\n", label, match.Tenants, paid)
	for _, list := range []struct {
		name string
		ids  []string
	}{{"paid", match.PaidTenantIDs}, {"tenants", match.TenantIDs}} {
		if len(list.ids) == 0 {
			continue
		}
		shown := list.ids[:min(len(list.ids), blockPreviewPrinted)]
		fmt.Fprintf(w, "  %s: %s\n", list.name, strings.Join(shown, ", "))
		if len(shown) < len(list.ids) {
			fmt.Fprintf(w, "  truncated: %d more with --output json\n", len(list.ids)-len(shown))
		}
	}
}
