package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/backup"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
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
	// erasureRecountPending is a service that found nothing left, before the last
	// count that late events can no longer change.
	erasureRecountPending = "waiting_for_the_last_count"
	// Only a person can say that a store holds nothing of the account any more.
	erasureNeedsConfirmation = "needs_confirmation"
	erasureConfirmed         = "confirmed_by_the_operator"
	// erasureNotApplicable is an outside system that the installation does not use.
	erasureNotApplicable = "not_applicable"
)

// Steps that this command treats in its own way.
const (
	erasureRecountStep = "recount"
	erasureBackupsStep = "backups"
)

// erasureBackupMargin allows for clocks that differ between the machine that
// made a backup and the database.
const erasureBackupMargin = 5 * time.Minute

// erasureMediaStep is the part of an erasure that covers recordings, clips,
// uploads and their files, in Foghorn's cells, object storage and on edges.
const erasureMediaStep = "media"

var emailAddress = regexp.MustCompile(`[^\s@]+@[^\s@]+\.[^\s@]+`)

type tenantEraseOptions struct {
	Reference, VerifiedBy, TenantName string
	Yes                               bool
	// Settle holds one <name>=<reason> for each decision about abuse and each
	// store that is confirmed.
	Settle []string
	// Backups are the locations searched for backups that hold the account.
	Backups []string
	// Again runs a recorded erasure again.
	Again bool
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
	RepeatedAt   string                 `json:"repeated_at,omitempty"`
	RepeatedBy   string                 `json:"repeated_by,omitempty"`
	Settled      []erasureSettled       `json:"settled_blockers"`
	Services     []erasureServiceStatus `json:"services"`
}

// erasureSettled is a decision about abuse that an operator settled, or a store
// that an operator confirmed to hold nothing of the account.
type erasureSettled struct {
	Blocker   string `json:"blocker"`
	Reason    string `json:"reason"`
	SettledBy string `json:"settled_by"`
	SettledAt string `json:"settled_at"`
	// Confirmation is set for a store.
	Confirmation bool     `json:"confirmation"`
	Checked      []string `json:"checked_locations,omitempty"`
	SupersededAt string   `json:"superseded_at,omitempty"`
}

type erasureServiceStatus struct {
	Service    string `json:"service"`
	CellID     string `json:"cell_id,omitempty"`
	Stage      int32  `json:"stage"`
	Erasure    string `json:"erasure"` // erased, not_applicable, waiting or not_erased.
	Deleted    int64  `json:"rows_deleted"`
	Anonymised int64  `json:"rows_anonymised"`
	Remaining  *int64 `json:"rows_remaining,omitempty"`
	Kept       int64  `json:"rows_kept"`
	KeptUntil  string `json:"kept_until,omitempty"`
	WaitingFor string `json:"waiting_for,omitempty"`
	// Unconfirmed is what was written off: nobody can confirm that it is deleted.
	Unconfirmed string `json:"unconfirmed,omitempty"`
	// KeptOutside is what an outside system must keep or cannot delete.
	KeptOutside string `json:"kept_outside,omitempty"`
	Failures    int32  `json:"failures"`
	LastError   string `json:"last_error,omitempty"`
	// Check says where to look before confirming this step.
	Check string `json:"check,omitempty"`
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
	settlements, err := parseErasureSettlements(opts.Settle)
	if err != nil {
		return err
	}
	confirmsBackups := slices.ContainsFunc(settlements, func(s *commodorepb.ErasureSettlement) bool { return s.GetBlocker() == erasureBackupsStep })
	switch {
	case confirmsBackups && len(opts.Backups) == 0:
		return errors.New("--settle backups needs --backups with every location that holds backups of this platform")
	case !confirmsBackups && len(opts.Backups) > 0:
		return errors.New("--backups belongs to --settle backups=<what you checked>; to only list backups use erase status")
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
		if confirmsBackups {
			checked, checkErr := checkErasureBackups(cmd.Context(), cmd.ErrOrStderr(), existing, opts.Backups)
			if checkErr != nil {
				return checkErr
			}
			for _, settlement := range settlements {
				if settlement.GetBlocker() == erasureBackupsStep {
					settlement.CheckedLocations = checked
				}
			}
		}
		if len(settlements) > 0 && !opts.Again {
			// Quartermaster may have erased the name already.
			callCtx, cancel = adminRPCContextTimeout(cmd.Context(), jwt, tenantEraseTimeout)
			defer cancel()
			if existing, err = client.Erase(callCtx, &commodorepb.AdminEraseTenantRequest{
				TenantId: tenantID, Reference: strings.TrimSpace(opts.Reference), VerificationMethod: strings.TrimSpace(opts.VerifiedBy), Settlements: settlements,
			}); err != nil {
				return err
			}
		}
		if !opts.Again {
			return renderErasureStatus(cmd.OutOrStdout(), tenantID, existing, asJSON)
		}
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
		Settlements: settlements, Again: opts.Again,
	})
	if err != nil {
		return err
	}
	return renderErasureStatus(cmd.OutOrStdout(), tenantID, request, asJSON)
}

// parseErasureSettlements reads --settle <name>=<reason>. Commodore checks that
// each names a decision about abuse that blocks this erasure, or a store that can
// be confirmed now.
func parseErasureSettlements(values []string) ([]*commodorepb.ErasureSettlement, error) {
	var settlements []*commodorepb.ErasureSettlement
	for _, value := range values {
		blocker, reason, _ := strings.Cut(value, "=")
		blocker, reason = strings.TrimSpace(blocker), strings.TrimSpace(reason)
		if blocker == "" || reason == "" {
			return nil, fmt.Errorf("--settle needs <name>=<reason>, got %q", value)
		}
		if strings.Contains(reason, "@") {
			return nil, fmt.Errorf("the reason of --settle %s is kept after the erasure and must not contain an e-mail address", blocker)
		}
		settlements = append(settlements, &commodorepb.ErasureSettlement{Blocker: blocker, Reason: reason})
	}
	return settlements, nil
}

// checkErasureBackups looks for backups that were started before the account was
// gone. It deletes none, and fails while one is left.
func checkErasureBackups(ctx context.Context, w io.Writer, request *commodorepb.AccountErasure, locations []string) ([]string, error) {
	var gone time.Time
	for _, service := range request.GetServices() {
		if service.GetService() == erasureRecountStep && service.GetState() == "completed" && service.GetCompletedAt() != nil {
			gone = service.GetCompletedAt().AsTime()
		}
	}
	if gone.IsZero() {
		return nil, errors.New("every backup still contains the account: the services have not finished erasing it; see erase status")
	}
	cutoff := gone.Add(erasureBackupMargin)
	var checked, left []string
	for _, raw := range locations {
		location, err := backup.ParseLocation(raw)
		if err != nil {
			return nil, err
		}
		if strings.Contains(location.String(), "@") {
			return nil, fmt.Errorf("backup location %s: a location that contains @ cannot be recorded", location)
		}
		sets, err := backup.FindSets(ctx, location)
		if err != nil {
			return nil, fmt.Errorf("look for backups at %s: %w", location, err)
		}
		fmt.Fprintf(w, "%s holds %d backups.\n", location, len(sets))
		for _, set := range sets {
			if set.Started.After(cutoff) {
				continue
			}
			note := ""
			if set.Cluster != "" {
				note = " of cluster " + set.Cluster
			}
			if !set.Complete {
				note += ", incomplete"
			}
			fmt.Fprintf(w, "  %s, started %s%s\n", set.Location, set.Started.UTC().Format(time.RFC3339), note)
			left = append(left, set.Location)
		}
		checked = append(checked, fmt.Sprintf("%s (%d newer backups)", location, len(sets)))
	}
	if len(left) > 0 {
		return nil, fmt.Errorf("%d backups were started before the account was gone at %s and can contain it; delete them, or wait until they are deleted, and repeat this command", len(left), gone.UTC().Format(time.RFC3339))
	}
	return checked, nil
}

func newAdminTenantsEraseStatusCmd() *cobra.Command {
	var backups []string
	cmd := &cobra.Command{
		Use:   "status <tenant-id>",
		Short: "Show how far each service is with erasing a tenant account",
		Long: `Show how far each service is with erasing a tenant account.

Commodore calls every service of a stage until it finds nothing left, and then
starts the next stage. A service is "erased", "waiting" with the reason, or "not
erased" yet. A service that has nothing left waits for the last count, which runs
when late events can no longer bring data back. A store that no service can read
"needs confirmation"; the output says what to look at and which command confirms
it. The account is erased only when the request is complete.

With --backups the command lists the backups that can still contain the account,
and exits with an error while there are any. It deletes none.`,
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
			if err = renderErasureStatus(cmd.OutOrStdout(), tenant.String(), state.GetErasure(), output == "json"); err != nil || len(backups) == 0 {
				return err
			}
			_, err = checkErasureBackups(cmd.Context(), cmd.ErrOrStderr(), state.GetErasure(), backups)
			return err
		},
	}
	cmd.Flags().StringArrayVar(&backups, "backups", nil, "directory or s3:// URL to search for backups that contain the account; repeat it for each")
	return cmd
}

func renderErasureStatus(w io.Writer, tenantID string, request *commodorepb.AccountErasure, asJSON bool) error {
	if request == nil {
		return fmt.Errorf("no erasure was requested for tenant %s", tenantID)
	}
	report := erasureStatusReport{
		TenantID: tenantID, RequestID: request.GetId(), Complete: request.GetState() == "completed", State: request.GetState(),
		Reference: request.GetReference(), VerifiedBy: request.GetVerificationMethod(), RequestedBy: request.GetRequestedBy(),
		RequestedAt: erasureTime(request.GetRequestedAt()), ProgressedAt: erasureTime(request.GetProgressedAt()), CompletedAt: erasureTime(request.GetCompletedAt()),
		RepeatedAt: erasureTime(request.GetRepeatedAt()), RepeatedBy: request.GetRepeatedBy(),
		Settled: []erasureSettled{}, Services: []erasureServiceStatus{},
	}
	for _, settlement := range request.GetSettlements() {
		report.Settled = append(report.Settled, erasureSettled{
			Blocker: settlement.GetBlocker(), Reason: settlement.GetReason(), SettledBy: settlement.GetSettledBy(), SettledAt: erasureTime(settlement.GetSettledAt()),
			Confirmation: slices.ContainsFunc(request.GetServices(), func(s *commodorepb.AccountErasureService) bool { return s.GetService() == settlement.GetBlocker() }),
			Checked:      settlement.GetCheckedLocations(), SupersededAt: erasureTime(settlement.GetSupersededAt()),
		})
	}
	stores, err := erasure.LoadStores()
	if err != nil {
		return err
	}
	for _, service := range request.GetServices() {
		report.Services = append(report.Services, erasureServiceStatus{
			Service: service.GetService(), CellID: service.GetCellId(), Stage: service.GetStage(), Erasure: erasureOf(request, service), Check: erasureCheck(stores, request, service),
			Deleted: service.GetRowsDeleted(), Anonymised: service.GetRowsAnonymised(), Remaining: service.RowsRemaining,
			Kept: service.GetRowsKept(), KeptUntil: erasureTime(service.GetKeptUntil()),
			WaitingFor: service.GetWaitingFor(), Unconfirmed: service.GetUnconfirmed(), KeptOutside: service.GetKeptOutside(), Failures: service.GetFailures(), LastError: service.GetLastError(),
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
	if report.RepeatedAt != "" {
		fmt.Fprintf(w, "The erasure was started again at %s.\n\n", report.RepeatedAt)
	}
	for _, settled := range report.Settled {
		line := fmt.Sprintf("Settled %s at %s: %s", ux.Text(settled.Blocker), settled.SettledAt, ux.Text(settled.Reason))
		if settled.Confirmation {
			line = fmt.Sprintf("Operator %s confirmed %s at %s: %s", ux.Text(settled.SettledBy), ux.Text(settled.Blocker), settled.SettledAt, ux.Text(settled.Reason))
		}
		if len(settled.Checked) > 0 {
			line += "; looked at " + ux.Text(strings.Join(settled.Checked, ", "))
		}
		if settled.SupersededAt != "" {
			line += "; no longer valid, the erasure was started again"
		}
		fmt.Fprintln(w, line)
	}
	if len(report.Settled) > 0 {
		fmt.Fprintln(w)
	}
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
		if service.KeptOutside != "" {
			detail = append(detail, "still there: "+ux.Text(service.KeptOutside))
		}
		if service.LastError != "" {
			detail = append(detail, fmt.Sprintf("failed %d times: %s", service.Failures, ux.Text(service.LastError)))
		}
		if service.KeptUntil != "" {
			detail = append(detail, "kept until "+dateOnly(service.KeptUntil))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%d\t%s\t%d\t%s\n", service.Stage, name, erasureLabel(service.Erasure), service.Deleted, service.Anonymised, remaining, service.Kept, strings.Join(detail, "; "))
	}
	if err = tw.Flush(); err != nil {
		return err
	}
	var open []erasureServiceStatus
	for _, service := range report.Services {
		if service.Check != "" {
			open = append(open, service)
		}
	}
	if len(open) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	ux.Subheading(w, "Needs your confirmation")
	fmt.Fprintln(w, "No service can answer for these. Look, and confirm each one on its own:")
	for _, service := range open {
		extra := ""
		if service.Service == erasureBackupsStep {
			extra = " --backups <location>"
		}
		fmt.Fprintf(w, "\n%s\n  Look at: %s\n  frameworks admin tenants erase %s --apply --reference %s --verified-by %s --settle %s%s\n",
			service.Service, service.Check, tenantID, ssh.ShellQuote(report.Reference), ssh.ShellQuote(report.VerifiedBy), ssh.ShellQuote(service.Service+"=<what you checked>"), extra)
	}
	return nil
}

// erasureCheck says where to look before confirming a step. It is empty for one
// that cannot be confirmed now.
func erasureCheck(stores *erasure.Stores, request *commodorepb.AccountErasure, service *commodorepb.AccountErasureService) string {
	state := erasureOf(request, service)
	if state != erasureNeedsConfirmation && (state != erasureWaiting || !service.GetNeedsConfirmation()) {
		return ""
	}
	if store := stores.Outside[service.GetService()]; store != nil {
		if store.Check != "" {
			return store.Check
		}
		return "What the table above says is not confirmed there."
	}
	return "Whether this platform runs the service, or ever did, and what it stored of the account."
}

// erasureRecounted reports whether the last count found nothing, after which no
// late event can bring data back.
func erasureRecounted(request *commodorepb.AccountErasure) bool {
	for _, service := range request.GetServices() {
		if service.GetService() == erasureRecountStep {
			return service.GetState() == "completed"
		}
	}
	return request.GetState() == "completed"
}

func erasureOf(request *commodorepb.AccountErasure, service *commodorepb.AccountErasureService) string {
	switch service.GetState() {
	case "completed":
		if service.GetNotApplicable() {
			return erasureNotApplicable
		}
		if service.GetNeedsConfirmation() {
			if slices.ContainsFunc(request.GetSettlements(), func(s *commodorepb.ErasureSettlement) bool {
				return s.GetBlocker() == service.GetService() && s.GetSupersededAt() == nil
			}) {
				return erasureConfirmed
			}
			if erasureRecounted(request) {
				return erasureNeedsConfirmation
			}
		}
		if !erasureRecounted(request) {
			return erasureRecountPending
		}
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
			return erasureOf(request, service)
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
