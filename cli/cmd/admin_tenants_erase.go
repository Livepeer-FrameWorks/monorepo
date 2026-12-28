package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// erasureCountTimeout bounds the count of one service, which reads every
	// table that holds account data.
	erasureCountTimeout = 2 * time.Minute

	erasureCounted     = "counted"
	erasureNotCounted  = "not_counted"
	erasureNotDeployed = "not_deployed"
	erasureFailed      = "failed"
)

// erasureServices are the services that store account data and the databases
// each one counts.
var erasureServices = []struct {
	name      string
	databases []string
	// uncounted is why the service has no count.
	uncounted string
	// serviceToken is set for a service that accepts no operator session.
	serviceToken bool
}{
	{name: "commodore", databases: []string{"commodore"}},
	{name: "quartermaster", databases: []string{"quartermaster"}},
	{name: "purser", databases: []string{"purser"}},
	{name: "foghorn", databases: []string{"foghorn"}},
	{name: "periscope-query", databases: []string{"periscope", erasure.ClickHouseDatabase}},
	{name: "navigator", databases: []string{"navigator"}, serviceToken: true},
	{name: "bosun", databases: []string{"bosun"}},
	{name: "lookout", databases: []string{"lookout"}},
	{name: "skipper", databases: []string{"skipper"}},
	{name: "network-observer", databases: []string{"network_observer"}, uncounted: "the service has no operator access"},
}

// erasureTarget is one place to count: a service, or one Foghorn cell.
type erasureTarget struct {
	Service     string
	Entry       string // The manifest entry; empty for the service itself.
	NotDeployed bool
	Err         error // Why the service cannot be reached.
	Count       func(ctx context.Context, tenantID string) (*erasurepb.CountTenantDataResponse, error)
}

type erasePreviewSource interface {
	RecordErasurePreview(ctx context.Context, tenantID string) error
	Targets(ctx context.Context) ([]erasureTarget, error)
	// Erasure returns the account's erasure request, or nil.
	Erasure(ctx context.Context, tenantID string) (*commodorepb.AccountErasure, error)
}

type erasurePreview struct {
	TenantID     string                 `json:"tenant_id"`
	PreviewOnly  bool                   `json:"preview_only"`
	Blockers     []erasureBlockerReport `json:"blockers"`
	Services     []erasureServiceReport `json:"services"`
	Stores       []erasureStoreReport   `json:"other_stores"`
	NotTraceable []erasureUntraceable   `json:"not_traceable"`

	requested bool
}

type erasureBlockerReport struct {
	Service string `json:"service"`
	Code    string `json:"code"`
	Detail  string `json:"detail"`
	// Name is what --settle calls it; empty for a blocker that must be removed.
	Name string `json:"name,omitempty"`
}

type erasureServiceReport struct {
	Service string               `json:"service"`
	Count   string               `json:"count"`   // counted, not_counted, not_deployed or failed.
	Erasure string               `json:"erasure"` // not_requested, not_erased, waiting or erased, from the erasure request.
	Detail  string               `json:"detail,omitempty"`
	Tables  []erasureTableReport `json:"tables"`
}

type erasureTableReport struct {
	Database          string   `json:"database"`
	Table             string   `json:"table"`
	Rule              string   `json:"rule"`
	Rows              int64    `json:"rows"`
	WouldDelete       int64    `json:"would_delete"`
	WouldAnonymise    int64    `json:"would_anonymise"`
	AnonymisedColumns []string `json:"anonymised_columns,omitempty"`
	Kept              int64    `json:"kept"`
	KeptUndated       int64    `json:"kept_without_end,omitempty"` // Part of kept.
	KeptUntil         string   `json:"kept_until,omitempty"`
	Basis             string   `json:"basis,omitempty"`
	Expires           int64    `json:"expires"`
	ExpiresBy         string   `json:"expires_by,omitempty"`
}

type erasureStoreReport struct {
	Kind         string `json:"kind"` // kafka, object_storage, redis or outside.
	Name         string `json:"name"`
	Rule         string `json:"rule"`
	Holds        string `json:"holds"`
	ExpiresAfter string `json:"expires_after,omitempty"`
	Erasure      string `json:"erasure"`
	// Check says where an operator looks before confirming the store.
	Check string `json:"check,omitempty"`
}

type erasureUntraceable struct {
	Table  string `json:"table"`
	Reason string `json:"reason"`
}

func newAdminTenantsEraseCmd() *cobra.Command {
	var opts tenantEraseOptions
	var apply bool
	cmd := &cobra.Command{
		Use:   "erase <tenant-id>",
		Short: "Preview or request the erasure of a closed tenant account",
		Long: `Preview what erasing a tenant account would delete, anonymise and keep, or
request the erasure with --apply.

Without --apply the command erases nothing. With --apply it records a request to
erase a closed account and asks for the tenant name. Commodore then erases the
account service by service, which cannot be undone; follow it with
"erase status". Commodore refuses an account that something blocks. The request
is complete only when every service and store has erased its part, and stays open
while one of them cannot.

Backups, service logs, metrics, operator notifications, language models and
search providers cannot be erased by a service. When all services have finished,
"erase status" shows for each one what to look at. Confirm it with
--settle <store>=<what you checked>, one store at a time. For backups also name
every location that holds them with --backups: the command lists the backups
there, deletes none, and refuses while one can still contain the account.

After a restore the data of erased accounts can be back. Run each erasure that
was open or finished after the backup was made again with --again and the same
reference. It also works when the restored database has no record of the request.

For each service it counts the rows that belong to the account and shows what the
erasure rules say about them: deleted, anonymised, kept until a date, or gone by
themselves at a date. It lists what blocks an erasure: an account that is still
open, the system tenant, an active platform operator, unsettled billing, a
prepaid balance, clusters or nodes that are still in use, and decisions about
abuse: a suspension, a blocked stream, a watch, or a blocklist entry. The block that
closing the account placed on its wallets does not count, and neither does access
that was refused for unpaid bills.

Settle a decision about abuse with --settle <blocker>=<reason>, once for each,
with the name the preview shows, for example suspended:3.
The reason is kept with the request. Repeat the command with the same reference to
settle a decision that was made after the request. Other blockers must be removed.

Message topics, stored media, caches and outside systems are listed without a
count.

Needs a platform-operator login. The access is appended to the operator
account's private history before anything is read. A service that cannot be
counted is reported, and the command then exits with an error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tenant, err := uuid.Parse(strings.TrimSpace(args[0]))
			if err != nil {
				return fmt.Errorf("expected a tenant UUID, got %q", args[0])
			}
			if !apply {
				for _, name := range []string{"reference", "verified-by", "tenant-name", "yes", "settle", "backups", "again"} {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--%s needs --apply", name)
					}
				}
			}
			source, jwt, cleanup, err := newLiveErasePreviewSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			if apply {
				return runTenantErase(cmd, source, jwt, tenant.String(), opts, output == "json")
			}
			return runTenantErasePreview(cmd.Context(), cmd.OutOrStdout(), source, jwt, tenant.String(), output == "json")
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "request the erasure; it cannot be undone")
	cmd.Flags().StringVar(&opts.Reference, "reference", "", "case number of the request, without the person's name or address (required with --apply)")
	cmd.Flags().StringVar(&opts.VerifiedBy, "verified-by", "", "how the requester was verified (required with --apply)")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "confirm the erasure with --tenant-name")
	cmd.Flags().StringVar(&opts.TenantName, "tenant-name", "", "exact tenant name required with --yes")
	cmd.Flags().StringArrayVar(&opts.Settle, "settle", nil, "settle one decision about abuse as <blocker>=<reason>, or confirm one store as <store>=<what you checked>; repeat it for each")
	cmd.Flags().StringArrayVar(&opts.Backups, "backups", nil, "directory or s3:// URL to search for backups, with --settle backups=...; repeat it for each")
	cmd.Flags().BoolVar(&opts.Again, "again", false, "erase an account again, after a restore brought its data back")
	cmd.AddCommand(newAdminTenantsEraseStatusCmd())
	return cmd
}

func runTenantErasePreview(ctx context.Context, w io.Writer, source erasePreviewSource, jwt, tenantID string, asJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	auditCtx, cancel := adminRPCContext(ctx, jwt)
	err := source.RecordErasurePreview(auditCtx, tenantID)
	cancel()
	if err != nil {
		return err
	}
	stateCtx, cancelState := adminRPCContext(ctx, jwt)
	request, err := source.Erasure(stateCtx, tenantID)
	cancelState()
	if err != nil {
		return err
	}
	targets, err := source.Targets(ctx)
	if err != nil {
		return err
	}
	report := erasurePreview{TenantID: tenantID, PreviewOnly: true, Blockers: []erasureBlockerReport{}, requested: request != nil}
	var failed []string
	for _, target := range targets {
		service := erasureServiceReport{Service: target.Service, Erasure: erasureStateOf(request, erasureStep(target.Service)), Tables: []erasureTableReport{}}
		if target.Entry != "" {
			service.Service = target.Entry
		}
		if target.NotDeployed {
			service.Count, service.Detail = erasureNotDeployed, "not in the manifest"
			report.Services = append(report.Services, service)
			continue
		}
		counted, countErr := (*erasurepb.CountTenantDataResponse)(nil), target.Err
		if countErr == nil {
			countCtx, cancelCount := adminRPCContextTimeout(ctx, jwt, erasureCountTimeout)
			counted, countErr = target.Count(countCtx, tenantID)
			cancelCount()
		}
		if countErr != nil {
			service.Count, service.Detail = erasureFailed, countErr.Error()
			if status.Code(countErr) == codes.Unimplemented {
				service.Detail = "the service runs an older release that cannot count account data"
			}
			failed = append(failed, service.Service)
			report.Services = append(report.Services, service)
			continue
		}
		service.Count = erasureCounted
		for _, table := range counted.GetTables() {
			service.Tables = append(service.Tables, erasureTable(table))
		}
		for _, blocker := range counted.GetBlockers() {
			report.Blockers = append(report.Blockers, erasureBlockerReport{Service: service.Service, Code: blocker.GetCode(), Detail: blocker.GetDetail(), Name: blocker.GetName()})
		}
		report.Services = append(report.Services, service)
	}
	for _, service := range erasureServices {
		if service.uncounted != "" {
			report.Services = append(report.Services, erasureServiceReport{
				Service: service.name, Count: erasureNotCounted, Erasure: erasureStateOf(request, service.name), Detail: service.uncounted, Tables: []erasureTableReport{},
			})
		}
	}
	if err = addRegisteredStores(&report, request); err != nil {
		return err
	}
	if asJSON {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	} else {
		err = renderErasurePreview(w, report)
	}
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("the preview is incomplete; not counted: %s", strings.Join(failed, ", "))
	}
	return nil
}

func erasureTable(count *erasurepb.TenantDataCount) erasureTableReport {
	table := erasureTableReport{
		Database: count.GetDatabase(), Table: count.GetTable(), Rule: count.GetRule(), Rows: count.GetRows(),
		WouldDelete: count.GetDeletedRows(), AnonymisedColumns: count.GetAnonymisedColumns(), Basis: count.GetBasis(),
	}
	until := ""
	if count.GetHeldUntil() != nil {
		until = count.GetHeldUntil().AsTime().UTC().Format(time.RFC3339)
	}
	switch erasure.Rule(count.GetRule()) {
	case erasure.RuleKeep:
		table.Kept, table.KeptUntil, table.KeptUndated = count.GetHeldRows(), until, count.GetUndatedRows()
	case erasure.RuleExpires:
		table.Expires, table.ExpiresBy = count.GetRows(), until
	}
	table.WouldAnonymise = count.GetAnonymisedRows()
	return table
}

// addRegisteredStores adds the data that no service counts: the stores that are
// not database tables, and tables whose rows name no account.
func addRegisteredStores(report *erasurePreview, request *commodorepb.AccountErasure) error {
	stores, err := erasure.LoadStores()
	if err != nil {
		return err
	}
	for _, group := range []struct {
		kind   string
		stores map[string]*erasure.Store
	}{{"object_storage", stores.ObjectStorage}, {"kafka", stores.Kafka}, {"redis", stores.Redis}, {"outside", stores.Outside}} {
		for name, store := range group.stores {
			if store.Rule == erasure.RuleNotPersonal {
				continue
			}
			entry := erasureStoreReport{Kind: group.kind, Name: name, Rule: string(store.Rule), Holds: store.Holds, Check: store.Check}
			switch {
			case store.Rule == erasure.RuleExpires:
				entry.Erasure = erasureExpires
			case group.kind == "outside" && name != "edge files":
				entry.Erasure = erasureStateOf(request, name)
			default:
				entry.Erasure = erasureStateOf(request, erasureMediaStep)
			}
			if store.After > 0 {
				entry.ExpiresAfter = shortRetention(time.Duration(store.After))
			}
			report.Stores = append(report.Stores, entry)
		}
	}
	slices.SortStableFunc(report.Stores, func(a, b erasureStoreReport) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Name, b.Name)
	})
	databases, err := erasure.Databases()
	if err != nil {
		return err
	}
	for _, database := range databases {
		registry, loadErr := erasure.Load(database)
		if loadErr != nil {
			return loadErr
		}
		for _, name := range registry.TableNames() {
			if reason := registry.Tables[name].Untraceable; reason != "" {
				report.NotTraceable = append(report.NotTraceable, erasureUntraceable{Table: name, Reason: reason})
			}
		}
	}
	return nil
}

func shortRetention(d time.Duration) string {
	if days := d / (24 * time.Hour); days > 0 && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", days)
	}
	text := d.String()
	text = strings.TrimSuffix(text, "0s")
	return strings.TrimSuffix(text, "0m")
}

func renderErasurePreview(w io.Writer, report erasurePreview) error {
	ux.Heading(w, "Erasure preview for tenant "+report.TenantID)
	fmt.Fprintln(w, "This is a preview; it erases nothing.")
	if report.requested {
		fmt.Fprintln(w, "An erasure was requested; see frameworks admin tenants erase status "+report.TenantID+".")
	} else {
		fmt.Fprintln(w, "No erasure was requested.")
	}

	fmt.Fprintln(w)
	ux.Subheading(w, "Blockers")
	if len(report.Blockers) == 0 {
		fmt.Fprintln(w, "None reported.")
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, blocker := range report.Blockers {
		name := blocker.Name
		if name == "" {
			name = blocker.Code
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", blocker.Service, name, ux.Text(blocker.Detail))
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w)
	ux.Subheading(w, "Services")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tERASURE\tROWS\tWOULD DELETE\tWOULD ANONYMISE\tKEPT\tEXPIRES\tCOUNT")
	for _, service := range report.Services {
		if service.Count != erasureCounted {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t-\t-\t%s: %s\n", service.Service, erasureLabel(service.Erasure), strings.ReplaceAll(service.Count, "_", " "), ux.Text(service.Detail))
			continue
		}
		var sum erasureTableReport
		for _, table := range service.Tables {
			sum.Rows += table.Rows
			sum.WouldDelete += table.WouldDelete
			sum.WouldAnonymise += table.WouldAnonymise
			sum.Kept += table.Kept
			sum.Expires += table.Expires
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\tcounted\n", service.Service, erasureLabel(service.Erasure), sum.Rows, sum.WouldDelete, sum.WouldAnonymise, sum.Kept, sum.Expires)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	for _, service := range report.Services {
		if len(service.Tables) == 0 {
			continue
		}
		fmt.Fprintln(w)
		ux.Subheading(w, "Tables of "+service.Service)
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, table := range service.Tables {
			fmt.Fprintf(tw, "%s\t%d rows\t%s\n", table.Table, table.Rows, strings.Join(erasureActions(table), "; "))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	fmt.Fprintln(w)
	ux.Subheading(w, "Other stores, without a count")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, store := range report.Stores {
		action := erasureLabel(store.Erasure)
		if store.ExpiresAfter != "" {
			action = "expires " + store.ExpiresAfter + " after it was written"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", strings.ReplaceAll(store.Kind, "_", " "), store.Name, action, store.Holds)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w)
	ux.Subheading(w, "Where to look before you confirm a store")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, store := range report.Stores {
		if store.Check != "" {
			fmt.Fprintf(tw, "%s\t%s\n", store.Name, store.Check)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w)
	ux.Subheading(w, "Tables that name no account, without a count")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, table := range report.NotTraceable {
		fmt.Fprintf(tw, "%s\t%s\n", table.Table, table.Reason)
	}
	return tw.Flush()
}

func erasureActions(table erasureTableReport) []string {
	var actions []string
	if table.WouldDelete > 0 {
		actions = append(actions, fmt.Sprintf("would delete %d", table.WouldDelete))
	}
	if table.Kept > 0 {
		var ends []string
		if dated := table.Kept - table.KeptUndated; dated > 0 {
			ends = append(ends, fmt.Sprintf("%d until %s", dated, dateOnly(table.KeptUntil)))
		}
		if table.KeptUndated > 0 {
			ends = append(ends, fmt.Sprintf("%d without an end", table.KeptUndated))
		}
		actions = append(actions, fmt.Sprintf("would keep %s (%s)", strings.Join(ends, " and "), table.Basis))
	}
	if table.Expires > 0 {
		if table.ExpiresBy == "" {
			actions = append(actions, fmt.Sprintf("%d already past their expiry", table.Expires))
		} else {
			actions = append(actions, fmt.Sprintf("%d expire by %s", table.Expires, dateOnly(table.ExpiresBy)))
		}
	}
	if table.WouldAnonymise > 0 {
		actions = append(actions, fmt.Sprintf("would anonymise %s in %d", strings.Join(table.AnonymisedColumns, ", "), table.WouldAnonymise))
	}
	return actions
}

func dateOnly(timestamp string) string {
	date, _, _ := strings.Cut(timestamp, "T")
	return date
}

// erasureStep names the part of an erasure that covers a service.
func erasureStep(service string) string {
	if service == "foghorn" {
		return erasureMediaStep
	}
	return service
}

// erasureEntries lists the manifest entries that run a service, one per cell
// for Foghorn. Without a manifest it is the service itself.
func erasureEntries(manifest *inventory.Manifest, service string) []string {
	if manifest == nil {
		return []string{""}
	}
	var entries []string
	for name, config := range manifest.Services {
		if config.Enabled && serviceDeployMatches(name, config, service) {
			entries = append(entries, name)
		}
	}
	slices.Sort(entries)
	return entries
}

type liveErasePreviewSource struct {
	cfg       fwcfg.Context
	commodore *commodore.GRPCClient
	resolver  *controlplane.Resolver
	clients   []*erasureclient.GRPCClient
}

func newLiveErasePreviewSource(ctx context.Context) (*liveErasePreviewSource, string, func(), error) {
	cfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	cm, _, cmCleanup, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	source := &liveErasePreviewSource{cfg: cfg, commodore: cm, resolver: controlplane.NewResolver(cfg)}
	return source, cfg.Auth.JWT, func() {
		for _, client := range source.clients {
			_ = client.Close()
		}
		source.resolver.Close()
		_ = cm.Close()
		cmCleanup()
	}, nil
}

func (s *liveErasePreviewSource) RecordErasurePreview(ctx context.Context, tenantID string) error {
	if err := s.commodore.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-erasure-preview", TargetId: tenantID}); err != nil {
		return diagnosticAccessError("tenant-erasure-preview", err)
	}
	return nil
}

func (s *liveErasePreviewSource) Erasure(ctx context.Context, tenantID string) (*commodorepb.AccountErasure, error) {
	state, err := s.commodore.AdminGetTenantAccountState(ctx, tenantID)
	return state.GetErasure(), err
}

func (s *liveErasePreviewSource) TenantName(ctx context.Context, tenantID string) (string, error) {
	client, _, cleanup, err := qmGRPCClientFromContext(ctx)
	if err != nil {
		return "", err
	}
	defer cleanup()
	defer client.Close()
	response, err := client.GetTenant(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if response.GetTenant().GetId() != tenantID {
		return "", fmt.Errorf("tenant not found")
	}
	return response.GetTenant().GetName(), nil
}

func (s *liveErasePreviewSource) Erase(ctx context.Context, req *commodorepb.AdminEraseTenantRequest) (*commodorepb.AccountErasure, error) {
	return s.commodore.AdminEraseTenant(ctx, req)
}

func (s *liveErasePreviewSource) Targets(ctx context.Context) ([]erasureTarget, error) {
	manifest, err := s.resolver.Manifest(ctx)
	if err != nil {
		return nil, err
	}
	var targets []erasureTarget
	for _, service := range erasureServices {
		if service.uncounted != "" {
			continue
		}
		entries := erasureEntries(manifest, service.name)
		if len(entries) == 0 {
			targets = append(targets, erasureTarget{Service: service.name, NotDeployed: true})
			continue
		}
		for _, entry := range entries {
			target := erasureTarget{Service: service.name}
			if entry != service.name {
				target.Entry = entry
			}
			serviceToken := ""
			if service.serviceToken {
				serviceToken = s.cfg.Auth.ServiceToken
			}
			client, dialErr := s.dial(ctx, service.name, target.Entry, serviceToken)
			switch {
			case dialErr != nil:
				target.Err = dialErr
			case service.serviceToken:
				target.Count = func(callCtx context.Context, tenantID string) (*erasurepb.CountTenantDataResponse, error) {
					return client.CountTenantData(context.WithValue(callCtx, ctxkeys.KeyJWTToken, ""), tenantID)
				}
			default:
				target.Count = client.CountTenantData
			}
			targets = append(targets, target)
		}
	}
	return targets, nil
}

func (s *liveErasePreviewSource) dial(ctx context.Context, service, entry, serviceToken string) (*erasureclient.GRPCClient, error) {
	var endpoint controlplane.Endpoint
	var err error
	if entry == "" {
		endpoint, err = s.resolver.ResolveGRPC(ctx, service)
	} else {
		endpoint, err = s.resolver.ResolveGRPCEntry(ctx, service, entry)
	}
	if err != nil {
		return nil, err
	}
	client, err := erasureclient.NewGRPCClient(erasureclient.GRPCConfig{
		Service: service, GRPCAddr: endpoint.Address, Timeout: erasureCountTimeout, Logger: logging.NewLogger(),
		ServiceToken: serviceToken, AllowInsecure: endpoint.AllowInsecure,
		CACertFile: endpoint.CACertFile, CACertPEM: endpoint.CACertPEM, ServerName: endpoint.ServerName,
	})
	if err != nil {
		return nil, err
	}
	s.clients = append(s.clients, client)
	return client, nil
}
