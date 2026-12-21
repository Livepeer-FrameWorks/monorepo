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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// containmentStaysNote is what an operator must know before unsuspending.
const containmentStaysNote = "Unsuspending restores access only. Everything containment revoked, disabled, blocked, evicted or deactivated stays that way."

const (
	containPreview = "preview"
	containApply   = "apply"
)

// tenantContainmentScope is what to contain of one tenant.
type tenantContainmentScope struct {
	TenantID string
	Reason   string
	// Selected holds the chosen capabilities as containSelection returns them.
	// Empty plans every capability except containWallets and cannot be applied.
	Selected []string
}

type tenantContainOptions struct {
	tenantContainmentScope
	Apply  bool
	Yes    bool
	JSON   bool
	In     io.Reader
	ErrOut io.Writer
}

type containmentResult struct {
	containmentItem
	Result string `json:"result"` // done or failed.
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
}

type containmentReport struct {
	TenantID   string   `json:"tenant_id"`
	TenantName string   `json:"tenant_name,omitempty"`
	Mode       string   `json:"mode"` // preview or apply.
	Reason     string   `json:"reason"`
	Selected   []string `json:"selected"`
	containmentInventory
	Results []containmentResult `json:"results"`
	// Remaining is what the selected capabilities still leave usable after the run.
	Remaining []containmentItem `json:"remaining"`
	// NotSelected counts what the unselected capabilities leave usable.
	NotSelected map[string]int `json:"not_selected,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
	Complete    bool           `json:"complete"`
}

func newAdminTenantsContainCmd() *cobra.Command {
	opts := tenantContainOptions{}
	var all, wallets bool
	chosen := make(map[string]*bool, len(containCapabilities))
	cmd := &cobra.Command{
		Use:   "contain <tenant-id>",
		Short: "Preview or apply the containment of an abusive tenant across every service",
		Long: `Preview or apply the containment of an abusive tenant across every service.

Without --apply the command changes nothing. It lists what the tenant can still
use by service, its state and what would be done with it, and the cluster
subscriptions and grants the tenant holds or gives, which are listed only.

--apply needs an explicit scope: --all, or the flag of each capability to
contain. It asks for the tenant name, suspends first so that nothing new is
created meanwhile, reads the inventory again and then handles one item at a time.
An item that fails does not stop the others. At the end it reads everything
again, lists what is still usable, and exits non-zero unless nothing is. A rerun
is safe and finishes a partial run.

--block-wallets also adds the tenant's wallet addresses to the platform
blocklist. --all does not include it.

Media, evidence and node fingerprints are kept, the account is not closed and no
network is blocked. Platform-owned clusters and nodes are never touched. The
system tenant and a tenant with an active platform operator are refused.

` + containmentStaysNote + `

Evicting nodes needs a platform context, as 'frameworks cluster nodes evict' does.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUUID(args[0]); err != nil {
				return err
			}
			opts.TenantID = uuid.MustParse(args[0]).String()
			opts.JSON, opts.In, opts.ErrOut = output == "json", cmd.InOrStdin(), cmd.ErrOrStderr()
			opts.Selected = containSelection(all, wallets, func(name string) bool { return *chosen[name] })
			if err := opts.validate(opts.Apply); err != nil {
				return err
			}
			svc, jwt, cleanup, err := newLiveContainmentServices(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			if opts.Apply {
				if err := requireContainmentContext(opts.Selected); err != nil {
					return err
				}
			}
			return runTenantContain(cmd.Context(), cmd.OutOrStdout(), svc, jwt, opts)
		},
	}
	cmd.Flags().StringVar(&opts.Reason, "reason", "", "reason recorded in the private operator audit of every service (required)")
	cmd.Flags().BoolVar(&opts.Apply, "apply", false, "perform the containment; without it the command only previews")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "skip typing the tenant name to confirm --apply")
	cmd.Flags().BoolVar(&all, "all", false, "select every capability except --block-wallets")
	for _, capability := range containCapabilities {
		chosen[capability.name] = cmd.Flags().Bool(capability.name, false, capability.usage)
	}
	cmd.Flags().BoolVar(&wallets, "block-wallets", false, "also add the tenant's wallet addresses to the platform blocklist; never part of --all")
	return cmd
}

func containSelection(all, wallets bool, chosen func(string) bool) []string {
	selected := []string{}
	for _, capability := range containCapabilities {
		if all || chosen(capability.name) {
			selected = append(selected, capability.name)
		}
	}
	if wallets {
		selected = append(selected, containWallets)
	}
	return selected
}

func (s tenantContainmentScope) validate(apply bool) error {
	if strings.TrimSpace(s.Reason) == "" {
		return fmt.Errorf("--reason is required")
	}
	if apply && len(s.Selected) == 0 {
		return fmt.Errorf("--apply needs an explicit scope: --all, or the flag of each capability to contain")
	}
	return nil
}

// requireContainmentContext refuses node eviction outside a platform context.
func requireContainmentContext(selected []string) error {
	if !slices.Contains(selected, containNodes) {
		return nil
	}
	ctxCfg, err := loadActiveContextLax()
	if err != nil {
		return err
	}
	if err = requireClusterLifecycleContext(ctxCfg); err != nil {
		return fmt.Errorf("--%s: %w", containNodes, err)
	}
	return nil
}

func newLiveContainmentServices(cmd *cobra.Command) (containmentServices, string, func(), error) {
	ctx := cmd.Context()
	var cleanups []func()
	cleanup := func() {
		for _, release := range slices.Backward(cleanups) {
			release()
		}
	}
	fail := func(err error) (containmentServices, string, func(), error) {
		cleanup()
		return containmentServices{}, "", nil, err
	}
	cfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return fail(err)
	}
	if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
		return fail(err)
	}
	c, _, release, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, release, func() { _ = c.Close() })
	qm, _, release, err := qmGRPCClientFromContext(ctx)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, release, func() { _ = qm.Close() })
	b, release, err := bosunGRPCClientFromContext(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, release)
	return containmentServices{commodore: c, quartermaster: qm, bosun: b, evictNode: containedNodeEviction(cmd)}, cfg.Auth.JWT, cleanup, nil
}

// containedNodeEviction evicts a node as 'cluster nodes evict' does, also when
// the node is not connected. Its progress goes to stderr, because stdout carries
// the report.
func containedNodeEviction(cmd *cobra.Command) func(context.Context, string, string) error {
	return func(ctx context.Context, clusterID, nodeID string) error {
		step := &cobra.Command{}
		step.SetContext(cmd.Context())
		step.SetOut(cmd.ErrOrStderr())
		step.SetErr(cmd.ErrOrStderr())
		return nodeFence{
			action:    "evict",
			setMode:   func(mode string) error { return setClusterNodeMode(step, clusterID, nodeID, mode) },
			setStatus: func(next string) error { return updateQuartermasterNodeStatus(step, nodeID, clusterID, next) },
		}.run(ctx, step.OutOrStdout())
	}
}

// planTenantContainment reads what the tenant can still use in the scope and
// changes nothing. It fails for a tenant that must not be contained. Reads that
// failed are in the report's Errors.
func planTenantContainment(ctx context.Context, svc containmentServices, jwt string, scope tenantContainmentScope) (*containmentReport, error) {
	if err := requireOperatorSession(jwt); err != nil {
		return nil, err
	}
	if err := scope.validate(false); err != nil {
		return nil, err
	}
	selected := scope.Selected
	if len(selected) == 0 {
		selected = containSelection(true, false, nil)
	}
	operator := func() (context.Context, context.CancelFunc) { return adminRPCContext(ctx, jwt) }
	inv := collectContainment(operator, svc, scope.TenantID, slices.Contains(selected, containWallets))
	if inv.protectedReason != "" {
		return nil, fmt.Errorf("tenant %s cannot be contained: %s; nothing was changed", scope.TenantID, inv.protectedReason)
	}
	report := &containmentReport{TenantID: scope.TenantID, TenantName: inv.tenantName, Mode: containPreview, Reason: scope.Reason, Selected: selected,
		containmentInventory: *inv, Results: []containmentResult{}, Remaining: []containmentItem{}}
	report.Items = inv.only(selected)
	report.warn(inv, selected)
	report.Complete = len(report.Items) == 0 && len(inv.Errors) == 0
	return report, nil
}

// applyTenantContainment carries out a plan of the same scope, reads everything
// again and records the outcome in the report. It does not ask for confirmation
// and prints nothing. It fails unless nothing in the scope is still usable; the
// report is filled in either way.
func applyTenantContainment(ctx context.Context, svc containmentServices, jwt string, scope tenantContainmentScope, report *containmentReport) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if err := scope.validate(true); err != nil {
		return err
	}
	if report.TenantID != scope.TenantID || !slices.Equal(report.Selected, scope.Selected) {
		return fmt.Errorf("the plan is for another tenant or scope; nothing was changed")
	}
	if !report.commodoreRead {
		return fmt.Errorf("cannot tell whether tenant %s is protected; nothing was changed: %s", scope.TenantID, strings.Join(report.Errors, "; "))
	}
	operator := func() (context.Context, context.CancelFunc) { return adminRPCContext(ctx, jwt) }
	wallets := slices.Contains(scope.Selected, containWallets)
	// The closing read decides what is incomplete, not the one the plan came from.
	report.Mode, report.Errors = containApply, nil
	if err := report.apply(operator, svc, scope, wallets); err != nil {
		report.Errors = append(report.Errors, err.Error())
	}

	after := collectContainment(operator, svc, scope.TenantID, wallets)
	report.Suspended, report.Closed = after.Suspended, after.Closed
	report.Access, report.AccessTruncated = after.Access, after.AccessTruncated
	report.Remaining = after.only(scope.Selected)
	report.Errors = append(report.Errors, after.Errors...)
	report.NotSelected = map[string]int{}
	for _, item := range after.Items {
		if !slices.Contains(scope.Selected, item.Capability) {
			report.NotSelected[item.Capability]++
		}
	}
	failed := 0
	for _, result := range report.Results {
		if result.Result == "failed" {
			failed++
		}
	}
	report.Complete = failed == 0 && len(report.Remaining) == 0 && len(report.Errors) == 0
	if !report.Complete {
		return fmt.Errorf("containment of tenant %s is incomplete: %d failed, %d still usable, %d reads or steps failed; rerun the command to finish it", scope.TenantID, failed, len(report.Remaining), len(report.Errors))
	}
	return nil
}

func runTenantContain(ctx context.Context, w io.Writer, svc containmentServices, jwt string, opts tenantContainOptions) error {
	if err := opts.validate(opts.Apply); err != nil {
		return err
	}
	report, err := planTenantContainment(ctx, svc, jwt, opts.tenantContainmentScope)
	if err != nil {
		return err
	}
	if !opts.Apply {
		if err = writeContainmentReport(w, report, opts.JSON); err != nil {
			return err
		}
		if len(report.Errors) > 0 {
			return fmt.Errorf("containment preview incomplete: %s", strings.Join(report.Errors, "; "))
		}
		return nil
	}
	plan := w
	if opts.JSON {
		plan = opts.ErrOut
	}
	writeContainmentPlan(plan, report)
	writeContainmentErrors(plan, report.Errors)
	if !opts.Yes {
		if err = confirmTenantContainment(opts, report.TenantName); err != nil {
			return err
		}
	}
	applyErr := applyTenantContainment(ctx, svc, jwt, opts.tenantContainmentScope, report)
	if report.Mode != containApply {
		return applyErr
	}
	if err = writeContainmentReport(w, report, opts.JSON); err != nil {
		return err
	}
	return applyErr
}

func (r *containmentReport) warn(inv *containmentInventory, selected []string) {
	if inv.commodoreRead && !inv.Suspended && !inv.Closed && !slices.Contains(selected, containSuspension) {
		r.Warnings = append(r.Warnings, "the tenant is not suspended and --suspension is not selected, so it can create new credentials during and after the run")
	}
	if slices.Contains(selected, containClusters) && !slices.Contains(selected, containNodes) && len(inv.only([]string{containNodes})) > 0 {
		r.Warnings = append(r.Warnings, "--nodes is not selected, so the nodes of the deactivated clusters keep their credentials")
	}
}

// apply suspends first and reads the inventory again, so that it also handles
// what was created since the plan was made. The returned error ends the run
// early; a failed item does not.
func (r *containmentReport) apply(operator rpcContext, svc containmentServices, scope tenantContainmentScope, wallets bool) error {
	items := r.Items
	if len(items) > 0 && items[0].Capability == containSuspension {
		err := r.applyItem(operator, svc, scope, items[0])
		// Bosun cannot tell a protected tenant, so a refused suspension ends the run.
		if code := status.Code(err); code == codes.FailedPrecondition || code == codes.PermissionDenied {
			return fmt.Errorf("the suspension was refused, so nothing else was attempted")
		}
		fresh := collectContainment(operator, svc, scope.TenantID, wallets)
		if fresh.protectedReason != "" {
			return fmt.Errorf("the tenant cannot be contained: %s; nothing else was attempted", fresh.protectedReason)
		}
		// The closing read reports the errors of a read that failed here too. What
		// this read missed is taken from the plan.
		items = mergeContainment(fresh.only(r.Selected), items[1:], len(fresh.Errors) > 0)
	}
	for _, item := range items {
		if item.Waiting || item.Capability == containSuspension {
			continue
		}
		_ = r.applyItem(operator, svc, scope, item) //nolint:errcheck // recorded in the item's result
	}
	return nil
}

// mergeContainment returns fresh, with the planned items it lacks when the fresh
// read was partial, in the order they are applied.
func mergeContainment(fresh, planned []containmentItem, partial bool) []containmentItem {
	if !partial {
		return fresh
	}
	for _, item := range planned {
		if !slices.ContainsFunc(fresh, func(have containmentItem) bool { return have.Capability == item.Capability && have.ID == item.ID }) {
			fresh = append(fresh, item)
		}
	}
	order := containSelection(true, true, nil)
	slices.SortStableFunc(fresh, func(a, b containmentItem) int {
		return slices.Index(order, a.Capability) - slices.Index(order, b.Capability)
	})
	return fresh
}

func (r *containmentReport) applyItem(operator rpcContext, svc containmentServices, scope tenantContainmentScope, item containmentItem) error {
	cctx, cancel := operator()
	defer cancel()
	detail, err := applyContainment(cctx, svc, scope.TenantID, scope.Reason, item)
	result := containmentResult{containmentItem: item, Result: "done", Detail: detail}
	if err != nil {
		result.Result, result.Error = "failed", err.Error()
	}
	r.Results = append(r.Results, result)
	return err
}

// confirmTenantContainment asks for the tenant's current name on stderr.
func confirmTenantContainment(opts tenantContainOptions, name string) error {
	if name == "" {
		return fmt.Errorf("the tenant name to confirm could not be read (--yes skips this); nothing was changed")
	}
	fmt.Fprintf(opts.ErrOut, "Apply this containment to %s (%s). Type the tenant name to confirm: ", name, opts.TenantID)
	typed, err := bufio.NewReader(opts.In).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read tenant name confirmation: %w", err)
	}
	if strings.TrimRight(typed, "\r\n") != name {
		return fmt.Errorf("tenant name confirmation does not match; nothing was changed")
	}
	return nil
}

func writeContainmentReport(w io.Writer, r *containmentReport, jsonOutput bool) error {
	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	if r.Mode == containPreview {
		writeContainmentPlan(w, r)
		writeContainmentErrors(w, r.Errors)
		_, _ = fmt.Fprintln(w, "\nPreview only; nothing was changed. Rerun with --apply and --all, or with the flag of each capability to contain.")
		return nil
	}
	_, _ = fmt.Fprintf(w, "\nResults (%d)\n", len(r.Results))
	for _, result := range r.Results {
		if result.Result == "failed" {
			ux.Fail(w, fmt.Sprintf("%s: %s", containmentLabel(result.containmentItem), result.Error))
			continue
		}
		ux.Success(w, fmt.Sprintf("%s: %s", containmentLabel(result.containmentItem), result.Detail))
	}
	_, _ = fmt.Fprintf(w, "\nStill usable after the run (%d)\n", len(r.Remaining))
	writeContainmentItems(w, r.Remaining)
	for _, capability := range containCapabilities {
		if count := r.NotSelected[capability.name]; count > 0 {
			_, _ = fmt.Fprintf(w, "  not selected: %s (%d)\n", capability.name, count)
		}
	}
	writeContainmentErrors(w, r.Errors)
	_, _ = fmt.Fprintln(w)
	if r.Complete {
		ux.Success(w, "Containment complete for the selected scope")
	} else {
		ux.Warn(w, "Containment incomplete; rerun the command to finish it")
	}
	_, _ = fmt.Fprintln(w, containmentStaysNote)
	return nil
}

// writeContainmentPlan prints the items of the selected scope, the cluster
// access and the warnings.
func writeContainmentPlan(w io.Writer, r *containmentReport) {
	ux.Heading(w, fmt.Sprintf("Containment of %s (%s)", dashIfEmpty(r.TenantName), r.TenantID))
	_, _ = fmt.Fprintf(w, "  suspended=%t closed=%t scope=%s\n", r.Suspended, r.Closed, strings.Join(r.Selected, ","))
	writeContainmentInventory(w, r.Items, r.Access, r.AccessTruncated)
	for _, warning := range r.Warnings {
		ux.Warn(w, warning)
	}
}

func writeContainmentInventory(w io.Writer, items []containmentItem, access []containmentAccess, truncated bool) {
	_, _ = fmt.Fprintf(w, "\nStill usable (%d)\n", len(items))
	writeContainmentItems(w, items)
	_, _ = fmt.Fprintf(w, "\nCluster subscriptions and grants, listed only (%d", len(access))
	if truncated {
		_, _ = fmt.Fprint(w, ", truncated")
	}
	_, _ = fmt.Fprintln(w, ")")
	for _, a := range access {
		_, _ = fmt.Fprintf(w, "  %s cluster=%s tenant=%s source=%s status=%s active=%t platform_owned=%t\n", a.Direction, a.ClusterID, a.TenantID, a.Source, dashIfEmpty(a.Status), a.Active, a.PlatformOwned)
	}
}

func writeContainmentItems(w io.Writer, items []containmentItem) {
	for _, item := range items {
		_, _ = fmt.Fprintf(w, "  [%s] %s: %s -> %s\n", item.Service, containmentLabel(item), item.State, item.Action)
	}
}

func containmentLabel(item containmentItem) string {
	label := item.Kind + " " + item.ID
	if item.Name != "" && item.Name != item.ID {
		label += fmt.Sprintf(" %q", item.Name)
	}
	if item.ClusterID != "" && item.ClusterID != item.ID {
		label += " cluster=" + item.ClusterID
	}
	return label
}

func writeContainmentErrors(w io.Writer, errs []string) {
	if len(errs) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\nIncomplete (%d)\n", len(errs))
	for _, err := range errs {
		_, _ = fmt.Fprintf(w, "  %s\n", err)
	}
}
