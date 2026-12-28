package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// tenantEraseTimeout bounds recording a request, for which Commodore asks
// Quartermaster and Purser what blocks it.
const tenantEraseTimeout = time.Minute

// States of an erasure, for the account and for each service and store.
const (
	erasureNotRequested = "not_requested"
	erasureNotErased    = "not_erased"
	erasureWaiting      = "waiting"
	erasureErased       = "erased"
	erasureExpires      = "expires"
)

// erasureMediaStep is the part of an erasure that covers recordings, clips,
// uploads and their files, in Foghorn's cells, object storage and on edges.
const erasureMediaStep = "media"

var emailAddress = regexp.MustCompile(`[^\s@]+@[^\s@]+\.[^\s@]+`)

type tenantEraseOptions struct {
	Reference, VerifiedBy, TenantName string
	Yes                               bool
}

type tenantEraseClient interface {
	Erasure(ctx context.Context, tenantID string) (*commodorepb.AccountErasure, error)
	TenantName(ctx context.Context, tenantID string) (string, error)
	Erase(ctx context.Context, req *commodorepb.AdminEraseTenantRequest) (*commodorepb.AccountErasure, error)
}

type erasureStatusReport struct {
	TenantID     string                 `json:"tenant_id"`
	RequestID    string                 `json:"request_id"`
	Complete     bool                   `json:"complete"`
	State        string                 `json:"state"` // requested, erasing or completed.
	Reference    string                 `json:"reference"`
	VerifiedBy   string                 `json:"verified_by"`
	RequestedBy  string                 `json:"requested_by"`
	RequestedAt  string                 `json:"requested_at,omitempty"`
	ProgressedAt string                 `json:"progressed_at,omitempty"`
	CompletedAt  string                 `json:"completed_at,omitempty"`
	Services     []erasureServiceStatus `json:"services"`
}

type erasureServiceStatus struct {
	Service    string `json:"service"`
	CellID     string `json:"cell_id,omitempty"`
	Stage      int32  `json:"stage"`
	Erasure    string `json:"erasure"` // erased, waiting or not_erased.
	Deleted    int64  `json:"rows_deleted"`
	Anonymised int64  `json:"rows_anonymised"`
	Remaining  *int64 `json:"rows_remaining,omitempty"`
	Kept       int64  `json:"rows_kept"`
	KeptUntil  string `json:"kept_until,omitempty"`
	WaitingFor string `json:"waiting_for,omitempty"`
	// Unconfirmed is what was written off: nobody can confirm that it is deleted.
	Unconfirmed string `json:"unconfirmed,omitempty"`
	Failures    int32  `json:"failures"`
	LastError   string `json:"last_error,omitempty"`
}

// runTenantErase records a request to erase a closed account, or shows the one
// that exists.
func runTenantErase(cmd *cobra.Command, client tenantEraseClient, jwt, tenantID string, opts tenantEraseOptions, asJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	for _, flag := range []struct{ name, value string }{{"--reference", opts.Reference}, {"--verified-by", opts.VerifiedBy}} {
		if strings.TrimSpace(flag.value) == "" {
			return fmt.Errorf("%s is required with --apply", flag.name)
		}
		if strings.Contains(flag.value, "@") {
			return fmt.Errorf("%s is kept after the erasure and must not contain an e-mail address", flag.name)
		}
	}
	if !opts.Yes && opts.TenantName != "" {
		return fmt.Errorf("--tenant-name requires --yes; omit both flags to confirm interactively")
	}
	callCtx, cancel := adminRPCContext(cmd.Context(), jwt)
	existing, err := client.Erasure(callCtx, tenantID)
	cancel()
	if err != nil {
		return err
	}
	if existing != nil {
		if existing.GetReference() != strings.TrimSpace(opts.Reference) {
			return fmt.Errorf("the account already has an erasure request with reference %s", existing.GetReference())
		}
		return renderErasureStatus(cmd.OutOrStdout(), tenantID, existing, asJSON)
	}
	callCtx, cancel = adminRPCContext(cmd.Context(), jwt)
	name, err := client.TenantName(callCtx, tenantID)
	cancel()
	if err != nil {
		return err
	}
	confirmed := opts.TenantName
	if !opts.Yes {
		fmt.Fprintf(cmd.ErrOrStderr(), "Erase all data of %s (%s). This cannot be undone. Type the tenant name to confirm: ", name, tenantID)
		if confirmed, err = bufio.NewReader(cmd.InOrStdin()).ReadString('\n'); err != nil {
			return fmt.Errorf("read tenant name confirmation: %w", err)
		}
		confirmed = strings.TrimSuffix(strings.TrimSuffix(confirmed, "\n"), "\r")
	}
	if err = confirmTenantClosure(name, confirmed, opts.Yes); err != nil {
		return err
	}
	callCtx, cancel = adminRPCContextTimeout(cmd.Context(), jwt, tenantEraseTimeout)
	defer cancel()
	request, err := client.Erase(callCtx, &commodorepb.AdminEraseTenantRequest{
		TenantId: tenantID, TenantName: confirmed, Reference: strings.TrimSpace(opts.Reference), VerificationMethod: strings.TrimSpace(opts.VerifiedBy),
	})
	if err != nil {
		return err
	}
	return renderErasureStatus(cmd.OutOrStdout(), tenantID, request, asJSON)
}

func newAdminTenantsEraseStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status <tenant-id>",
		Short: "Show how far each service is with erasing a tenant account",
		Long: `Show how far each service is with erasing a tenant account.

Commodore calls every service of a stage until it finds nothing left, and then
starts the next stage. A service is "erased", "waiting" with the reason, or "not
erased" yet. The account is erased only when the request is complete.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tenant, err := uuid.Parse(strings.TrimSpace(args[0]))
			if err != nil {
				return fmt.Errorf("expected a tenant UUID, got %q", args[0])
			}
			state, err := readTenantAccountState(cmd.Context(), tenant.String())
			if err != nil {
				return err
			}
			return renderErasureStatus(cmd.OutOrStdout(), tenant.String(), state.GetErasure(), output == "json")
		},
	}
}

func renderErasureStatus(w io.Writer, tenantID string, request *commodorepb.AccountErasure, asJSON bool) error {
	if request == nil {
		return fmt.Errorf("no erasure was requested for tenant %s", tenantID)
	}
	report := erasureStatusReport{
		TenantID: tenantID, RequestID: request.GetId(), Complete: request.GetState() == "completed", State: request.GetState(),
		Reference: request.GetReference(), VerifiedBy: request.GetVerificationMethod(), RequestedBy: request.GetRequestedBy(),
		RequestedAt: erasureTime(request.GetRequestedAt()), ProgressedAt: erasureTime(request.GetProgressedAt()), CompletedAt: erasureTime(request.GetCompletedAt()),
		Services: []erasureServiceStatus{},
	}
	for _, service := range request.GetServices() {
		report.Services = append(report.Services, erasureServiceStatus{
			Service: service.GetService(), CellID: service.GetCellId(), Stage: service.GetStage(), Erasure: erasureOf(service),
			Deleted: service.GetRowsDeleted(), Anonymised: service.GetRowsAnonymised(), Remaining: service.RowsRemaining,
			Kept: service.GetRowsKept(), KeptUntil: erasureTime(service.GetKeptUntil()),
			WaitingFor: service.GetWaitingFor(), Unconfirmed: service.GetUnconfirmed(), Failures: service.GetFailures(), LastError: service.GetLastError(),
		})
	}
	if asJSON {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	ux.Heading(w, "Erasure of tenant "+tenantID)
	outcome := "The erasure is not complete."
	if report.Complete {
		outcome = "The erasure was completed at " + report.CompletedAt + "."
	}
	fmt.Fprintln(w, outcome)
	fmt.Fprintf(w, "Reference %s, verified by %s, requested at %s, last progress at %s.\n\n", ux.Text(report.Reference), ux.Text(report.VerifiedBy), report.RequestedAt, report.ProgressedAt)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STAGE\tSERVICE\tERASURE\tDELETED\tANONYMISED\tREMAINING\tKEPT\tDETAIL")
	for _, service := range report.Services {
		name, remaining := service.Service, "-"
		if service.CellID != "" {
			name += " " + service.CellID
		}
		if service.Remaining != nil {
			remaining = fmt.Sprint(*service.Remaining)
		}
		var detail []string
		if service.WaitingFor != "" {
			detail = append(detail, ux.Text(service.WaitingFor))
		}
		if service.Unconfirmed != "" {
			detail = append(detail, "deletion not confirmed: "+ux.Text(service.Unconfirmed))
		}
		if service.LastError != "" {
			detail = append(detail, fmt.Sprintf("failed %d times: %s", service.Failures, ux.Text(service.LastError)))
		}
		if service.KeptUntil != "" {
			detail = append(detail, "kept until "+dateOnly(service.KeptUntil))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\t%s\t%d\t%s\n", service.Stage, name, erasureLabel(service.Erasure), service.Deleted, service.Anonymised, remaining, service.Kept, strings.Join(detail, "; "))
	}
	return tw.Flush()
}

func erasureOf(service *commodorepb.AccountErasureService) string {
	switch service.GetState() {
	case "completed":
		return erasureErased
	case "waiting":
		return erasureWaiting
	default:
		return erasureNotErased
	}
}

// erasureStateOf is what the request says about a service or an outside store.
func erasureStateOf(request *commodorepb.AccountErasure, name string) string {
	if request == nil {
		return erasureNotRequested
	}
	for _, service := range request.GetServices() {
		if service.GetService() == name {
			return erasureOf(service)
		}
	}
	return erasureNotErased
}

func erasureLabel(state string) string { return strings.ReplaceAll(state, "_", " ") }

func erasureTime(at *timestamppb.Timestamp) string {
	if at == nil {
		return ""
	}
	return at.AsTime().UTC().Format(time.RFC3339)
}

// warnAboutEmailInReason warns when the reason of an operator command names a
// person. Reasons are kept in audits and operator notes.
func warnAboutEmailInReason(cmd *cobra.Command) {
	if reason := cmd.Flags().Lookup("reason"); reason != nil && emailAddress.MatchString(reason.Value.String()) {
		ux.Warn(cmd.ErrOrStderr(), "--reason contains an e-mail address. Reasons are kept in audit records; name the account by its tenant ID instead.")
	}
}
