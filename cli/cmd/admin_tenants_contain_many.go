package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"frameworks/cli/internal/ux"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// containManyMaxTenants keeps a plan short enough for an operator to read.
const containManyMaxTenants = 100

const (
	containManyPlanned      = "planned"
	containManyComplete     = "complete"
	containManyIncomplete   = "incomplete"
	containManyFailed       = "failed" // Nothing was attempted for the tenant.
	containManyNotAttempted = "not_attempted"
)

// tenantContainer plans and applies the containment of one tenant.
type tenantContainer struct {
	plan  func(context.Context, tenantContainmentScope) (*containmentReport, error)
	apply func(context.Context, tenantContainmentScope, *containmentReport) error
}

type containManyOptions struct {
	TenantIDs []string
	Reason    string
	Selected  []string
	Apply     bool
	Yes       bool
	JSON      bool
	In        io.Reader
	ErrOut    io.Writer
}

type containManyTenant struct {
	TenantID string             `json:"tenant_id"`
	Result   string             `json:"result"`
	Error    string             `json:"error,omitempty"`
	Report   *containmentReport `json:"report,omitempty"`
}

type containManyReport struct {
	Mode     string              `json:"mode"` // preview or apply.
	Complete bool                `json:"complete"`
	Tenants  []containManyTenant `json:"tenants"`
}

func newAdminTenantsContainManyCmd() *cobra.Command {
	opts := containManyOptions{}
	var file string
	var all, wallets bool
	chosen := make(map[string]*bool, len(containCapabilities))
	cmd := &cobra.Command{
		Use:   "contain-many [tenant-id...]",
		Short: "Preview or apply the containment of an explicit list of tenants",
		Long: fmt.Sprintf(`Preview or apply the containment of an explicit list of tenants.

Name every tenant by its ID, as arguments, in --file, or both. The command never
selects a tenant by itself, and takes at most %d. Each tenant is handled exactly
as 'admin tenants contain' handles it, with the same scope flags.

Without --apply the command changes nothing and prints the plan of each tenant.
--apply prints every plan first and asks once for confirmation. A tenant that
cannot be contained, or whose containment is incomplete, does not stop the
others. The result of each tenant is printed, and the command exits non-zero
unless every tenant is contained. A rerun is safe.

`, containManyMaxTenants) + containmentStaysNote,
		RunE: func(cmd *cobra.Command, args []string) error {
			ids := args
			if file != "" {
				in, closeFile, err := openInputFile(cmd, file)
				if err != nil {
					return err
				}
				listed, err := readTenantIDs(in)
				closeFile()
				if err != nil {
					return err
				}
				ids = append(slices.Clone(args), listed...)
			}
			if file == "-" && opts.Apply && !opts.Yes {
				return fmt.Errorf("--file - leaves no input to confirm on; use a file, or --yes")
			}
			var err error
			if opts.TenantIDs, err = containManyTenants(ids); err != nil {
				return err
			}
			opts.JSON, opts.In, opts.ErrOut = output == "json", cmd.InOrStdin(), cmd.ErrOrStderr()
			opts.Selected = containSelection(all, wallets, func(name string) bool { return *chosen[name] })
			if err = opts.scope("").validate(opts.Apply); err != nil {
				return err
			}
			svc, jwt, cleanup, err := newLiveContainmentServices(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			if opts.Apply {
				if err = requireContainmentContext(opts.Selected); err != nil {
					return err
				}
			}
			return runTenantsContainMany(cmd.Context(), cmd.OutOrStdout(), newTenantContainer(svc, jwt), opts)
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "file with one tenant ID per line, # starts a comment, or -")
	cmd.Flags().StringVar(&opts.Reason, "reason", "", "reason recorded in the private operator audit of every service (required)")
	cmd.Flags().BoolVar(&opts.Apply, "apply", false, "perform the containment; without it the command only previews")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "skip the typed confirmation of --apply")
	cmd.Flags().BoolVar(&all, "all", false, "select every capability except --block-wallets")
	for _, capability := range containCapabilities {
		chosen[capability.name] = cmd.Flags().Bool(capability.name, false, capability.usage)
	}
	cmd.Flags().BoolVar(&wallets, "block-wallets", false, "also add the tenants' wallet addresses to the platform blocklist; never part of --all")
	return cmd
}

func newTenantContainer(svc containmentServices, jwt string) tenantContainer {
	return tenantContainer{
		plan: func(ctx context.Context, scope tenantContainmentScope) (*containmentReport, error) {
			return planTenantContainment(ctx, svc, jwt, scope)
		},
		apply: func(ctx context.Context, scope tenantContainmentScope, report *containmentReport) error {
			return applyTenantContainment(ctx, svc, jwt, scope, report)
		},
	}
}

func (o containManyOptions) scope(tenantID string) tenantContainmentScope {
	return tenantContainmentScope{TenantID: tenantID, Reason: o.Reason, Selected: o.Selected}
}

func readTenantIDs(in io.Reader) ([]string, error) {
	var ids []string
	scanner := bufio.NewScanner(in)
	for line := 1; scanner.Scan(); line++ {
		id, _, _ := strings.Cut(scanner.Text(), "#")
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if err := validateUUID(id); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		ids = append(ids, id)
	}
	return ids, scanner.Err()
}

// containManyTenants returns each named tenant once, in the order given. One
// invalid ID refuses the whole list.
func containManyTenants(ids []string) ([]string, error) {
	var tenants []string
	for _, id := range ids {
		if err := validateUUID(id); err != nil {
			return nil, err
		}
		if id = uuid.MustParse(id).String(); !slices.Contains(tenants, id) {
			tenants = append(tenants, id)
		}
	}
	if len(tenants) == 0 {
		return nil, fmt.Errorf("name at least one tenant ID, as an argument or in --file")
	}
	if len(tenants) > containManyMaxTenants {
		return nil, fmt.Errorf("%d tenants named; at most %d can be contained in one run", len(tenants), containManyMaxTenants)
	}
	return tenants, nil
}

func runTenantsContainMany(ctx context.Context, w io.Writer, container tenantContainer, opts containManyOptions) error {
	report := containManyReport{Mode: containPreview, Tenants: make([]containManyTenant, 0, len(opts.TenantIDs))}
	// Plans go to stderr when stdout carries the JSON report.
	progress := w
	if opts.JSON {
		progress = opts.ErrOut
	}
	planned := 0
	for _, id := range opts.TenantIDs {
		tenant := containManyTenant{TenantID: id, Result: containManyPlanned}
		plan, err := container.plan(ctx, opts.scope(id))
		if err != nil {
			tenant.Result, tenant.Error = containManyFailed, err.Error()
			ux.Fail(progress, fmt.Sprintf("%s: %v", id, err))
		} else {
			tenant.Report = plan
			planned++
			writeContainmentPlan(progress, plan)
			writeContainmentErrors(progress, plan.Errors)
			if !opts.Apply && len(plan.Errors) > 0 {
				tenant.Result, tenant.Error = containManyIncomplete, strings.Join(plan.Errors, "; ")
			}
		}
		report.Tenants = append(report.Tenants, tenant)
	}
	if !opts.Apply {
		return finishContainMany(w, &report, opts.JSON)
	}
	if planned == 0 {
		return fmt.Errorf("none of the %d tenants can be contained; nothing was changed", len(opts.TenantIDs))
	}
	if !opts.Yes {
		if err := confirmContainMany(opts, planned); err != nil {
			return err
		}
	}

	report.Mode = containApply
	for i := range report.Tenants {
		tenant := &report.Tenants[i]
		if tenant.Report == nil {
			continue
		}
		if ctx.Err() != nil {
			tenant.Result, tenant.Error = containManyNotAttempted, ctx.Err().Error()
			continue
		}
		tenant.Result = containManyComplete
		if err := container.apply(ctx, opts.scope(tenant.TenantID), tenant.Report); err != nil {
			tenant.Result, tenant.Error = containManyIncomplete, err.Error()
			if tenant.Report.Mode != containApply {
				tenant.Result = containManyFailed
			}
		}
		if tenant.Report.Mode == containApply {
			ux.Heading(progress, "Containment of "+tenant.TenantID)
			if err := writeContainmentReport(progress, tenant.Report, false); err != nil {
				return err
			}
		}
	}
	return finishContainMany(w, &report, opts.JSON)
}

func confirmContainMany(opts containManyOptions, planned int) error {
	phrase := fmt.Sprintf("contain %d tenants", planned)
	if planned == 1 {
		phrase = "contain 1 tenant"
	}
	fmt.Fprintf(opts.ErrOut, "\nApply these containments. Type %q to confirm: ", phrase)
	typed, err := bufio.NewReader(opts.In).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read confirmation: %w; nothing was changed", err)
	}
	if strings.TrimSpace(typed) != phrase {
		return fmt.Errorf("confirmation does not match; nothing was changed")
	}
	return nil
}

// finishContainMany prints the result of every tenant and fails unless all of
// them were planned or contained.
func finishContainMany(w io.Writer, report *containManyReport, jsonOutput bool) error {
	unfinished := 0
	for _, tenant := range report.Tenants {
		if tenant.Result != containManyPlanned && tenant.Result != containManyComplete {
			unfinished++
		}
	}
	report.Complete = report.Mode == containApply && unfinished == 0
	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(w, "\nTenants (%d)\n", len(report.Tenants))
		for _, tenant := range report.Tenants {
			line := "  " + tenant.TenantID + " " + tenant.Result
			if tenant.Error != "" {
				line += ": " + tenant.Error
			}
			fmt.Fprintln(w, line)
		}
		if report.Mode == containPreview {
			fmt.Fprintln(w, "Preview only; nothing was changed.")
		}
	}
	if unfinished > 0 {
		return fmt.Errorf("%d of %d tenants not finished", unfinished, len(report.Tenants))
	}
	return nil
}
