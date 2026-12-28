package grpc

import (
	"context"
	"slices"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Kinds of facts Commodore owns.
const (
	factSignInAddress = "sign_in_address"
	factWallet        = "wallet"
	factMailbox       = "email_mailbox"
	factMailDomain    = "email_domain"
	factRestreamHost  = "restream_host"
)

const (
	sharedFactDefaultTenants = 20
	sharedFactMaxTenants     = 500
	// sharedFactMaxValues bounds how many values of one kind are compared.
	sharedFactMaxValues = 100

	pushTargetHostPageRows = 1000
	// pushTargetHostMaxRows bounds the push targets one call decrypts.
	pushTargetHostMaxRows = 50000

	previewDefaultTenants = 500
	previewMaxTenants     = 1000
)

var sharedAccountFactKinds = []string{factSignInAddress, factWallet, factMailbox, factMailDomain, factRestreamHost}

// sharedFactRow is the shape every shared-fact query returns.
type sharedFactRow = commodoredb.ListTenantsSharingWalletsRow

func evmChainTypes() []string {
	chains := make([]string, 0, len(auth.ValidChainTypes))
	for _, chain := range auth.ValidChainTypes {
		chains = append(chains, string(chain))
	}
	return chains
}

// sharedAccountFactsRead collects one answer.
type sharedAccountFactsRead struct {
	q        *commodoredb.Queries
	tenantID string
	value    string // Only this value when set.
	after    string
	limit    int32
	out      *commonpb.ListSharedTenantFactsResponse
}

func (r *sharedAccountFactsRead) truncate(kind string) {
	if !slices.Contains(r.out.TruncatedKinds, kind) {
		r.out.TruncatedKinds = append(r.out.TruncatedKinds, kind)
	}
}

// values keeps the requested value, or at most sharedFactMaxValues of them.
func (r *sharedAccountFactsRead) values(kind string, all []string) []string {
	if r.value != "" {
		if slices.Contains(all, r.value) {
			return []string{r.value}
		}
		// The value may lie past the bound, so its absence is not an answer.
		if len(all) > sharedFactMaxValues {
			r.truncate(kind)
		}
		return nil
	}
	if len(all) > sharedFactMaxValues {
		r.truncate(kind)
		all = all[:sharedFactMaxValues]
	}
	return all
}

func (r *sharedAccountFactsRead) add(kind string, rows []sharedFactRow) {
	for _, row := range rows {
		fact := &commonpb.SharedTenantFact{Kind: kind, Value: row.Value, OtherTenants: row.OtherTenants, TenantIds: row.TenantIds}
		if len(fact.TenantIds) > int(r.limit) {
			fact.TenantIds, fact.TenantIdsTruncated = fact.TenantIds[:r.limit], true
		}
		r.out.Facts = append(r.out.Facts, fact)
	}
}

func (r *sharedAccountFactsRead) signInAddresses(ctx context.Context) error {
	addresses, err := r.q.ListTenantSignInAddresses(ctx, commodoredb.ListTenantSignInAddressesParams{TenantID: r.tenantID, RowLimit: sharedFactMaxValues + 1})
	if err != nil {
		return err
	}
	values := r.values(factSignInAddress, addresses)
	if len(values) == 0 {
		return nil
	}
	rows, err := r.q.ListTenantsSharingSignInAddresses(ctx, commodoredb.ListTenantsSharingSignInAddressesParams{
		TenantID: r.tenantID, FactValues: values, AfterTenantID: r.after, RowLimit: r.limit + 1,
	})
	for _, row := range rows {
		r.add(factSignInAddress, []sharedFactRow{sharedFactRow(row)})
	}
	return err
}

func (r *sharedAccountFactsRead) wallets(ctx context.Context) error {
	wallets, err := r.q.ListTenantWalletAddresses(ctx, r.tenantID)
	if err != nil {
		return err
	}
	values := r.values(factWallet, slices.Compact(wallets))
	if len(values) == 0 {
		return nil
	}
	rows, err := r.q.ListTenantsSharingWallets(ctx, commodoredb.ListTenantsSharingWalletsParams{
		TenantID: r.tenantID, ChainTypes: evmChainTypes(), FactValues: values, AfterTenantID: r.after, RowLimit: r.limit + 1,
	})
	r.add(factWallet, rows)
	return err
}

func (r *sharedAccountFactsRead) mail(ctx context.Context, mailboxes, domains bool) error {
	rows, err := r.q.ListTenantMailboxes(ctx, commodoredb.ListTenantMailboxesParams{TenantID: r.tenantID, RowLimit: sharedFactMaxValues + 1})
	if err != nil {
		return err
	}
	if mailboxes {
		all := make([]string, 0, len(rows))
		for _, row := range rows {
			all = append(all, row.Mailbox)
		}
		if values := r.values(factMailbox, slices.Compact(all)); len(values) > 0 {
			shared, sharedErr := r.q.ListTenantsSharingMailboxes(ctx, commodoredb.ListTenantsSharingMailboxesParams{
				TenantID: r.tenantID, FactValues: values, AfterTenantID: r.after, RowLimit: r.limit + 1,
			})
			if sharedErr != nil {
				return sharedErr
			}
			for _, row := range shared {
				r.add(factMailbox, []sharedFactRow{sharedFactRow(row)})
			}
		}
	}
	if !domains {
		return nil
	}
	all := make([]string, 0, len(rows))
	for _, row := range rows {
		all = append(all, row.Domain)
	}
	slices.Sort(all)
	// Enough mailboxes to pass the bound may hide a domain, however few remain.
	if len(rows) > sharedFactMaxValues {
		r.truncate(factMailDomain)
	}
	values := slices.Compact(all)
	if r.value != "" {
		values = slices.DeleteFunc(values, func(domain string) bool { return domain != r.value })
	}
	if len(values) == 0 {
		return nil
	}
	shared, err := r.q.ListTenantsSharingMailDomains(ctx, commodoredb.ListTenantsSharingMailDomainsParams{
		TenantID: r.tenantID, FactValues: values, AfterTenantID: r.after, RowLimit: r.limit + 1,
	})
	for _, row := range shared {
		r.add(factMailDomain, []sharedFactRow{sharedFactRow(row)})
	}
	return err
}

// restreamHosts compares the hosts of the tenant's push targets with every
// other tenant's. Only hosts leave this function.
func (r *sharedAccountFactsRead) restreamHosts(ctx context.Context, s *CommodoreServer) error {
	host := func(stored string) string {
		if s.fieldEncryptor == nil {
			return ""
		}
		plain, err := s.fieldEncryptor.Decrypt(stored)
		if err != nil {
			return ""
		}
		return blocklist.URIHost(plain)
	}
	own, err := r.q.ListTenantPushTargetsForInventory(ctx, commodoredb.ListTenantPushTargetsForInventoryParams{TenantID: r.tenantID, RowLimit: tenantInventoryEndpointLimit + 1})
	if err != nil {
		return err
	}
	if len(own) > tenantInventoryEndpointLimit {
		r.truncate(factRestreamHost)
	}
	hosts := make([]string, 0, len(own))
	for _, row := range own {
		if found := host(row.TargetUri); found != "" {
			hosts = append(hosts, found)
		} else {
			r.out.UnreadableValues++
		}
	}
	slices.Sort(hosts)
	hosts = r.values(factRestreamHost, slices.Compact(hosts))
	if len(hosts) == 0 {
		return nil
	}
	sharers := make(map[string]map[string]bool, len(hosts))
	for _, value := range hosts {
		sharers[value] = map[string]bool{}
	}
	for after, read := uuid.Nil.String(), 0; ; {
		page, pageErr := r.q.ListPushTargetHostPage(ctx, commodoredb.ListPushTargetHostPageParams{AfterID: after, RowLimit: pushTargetHostPageRows})
		if pageErr != nil {
			return pageErr
		}
		for _, row := range page {
			after = row.ID
			if row.TenantID == r.tenantID {
				continue
			}
			found := host(row.TargetUri)
			if found == "" {
				r.out.UnreadableValues++
			} else if tenants := sharers[found]; tenants != nil {
				tenants[row.TenantID] = true
			}
		}
		if len(page) < pushTargetHostPageRows {
			break
		}
		if read += len(page); read >= pushTargetHostMaxRows {
			r.truncate(factRestreamHost)
			break
		}
	}
	for _, value := range hosts {
		ids := make([]string, 0, len(sharers[value]))
		for id := range sharers[value] {
			if id > r.after {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		if others := len(sharers[value]); others > 0 {
			r.add(factRestreamHost, []sharedFactRow{{Value: value, OtherTenants: int64(others), TenantIds: ids}})
		}
	}
	return nil
}

// AdminListSharedAccountFacts answers which account facts of one tenant other
// tenants hold too, and how many hold each. It judges nothing: a fact many
// tenants share says little. Only platform-operator JWTs may call it.
func (s *CommodoreServer) AdminListSharedAccountFacts(ctx context.Context, req *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	kinds := req.GetKinds()
	if len(kinds) == 0 {
		kinds = sharedAccountFactKinds
	}
	for _, kind := range kinds {
		if !slices.Contains(sharedAccountFactKinds, kind) {
			return nil, status.Errorf(codes.InvalidArgument, "kinds must be among %s", strings.Join(sharedAccountFactKinds, ", "))
		}
	}
	value := strings.TrimSpace(req.GetValue())
	if value != "" && len(req.GetKinds()) != 1 {
		return nil, status.Error(codes.InvalidArgument, "value needs exactly one kind")
	}
	after, err := afterTenant(req.GetAfterTenantId())
	if err != nil {
		return nil, err
	}
	read := &sharedAccountFactsRead{
		q: commodoredb.New(s.dbFor(ctx)), tenantID: tenant.String(), value: value, after: after,
		limit: pageLimit(req.GetLimit(), sharedFactDefaultTenants, sharedFactMaxTenants),
		out:   &commonpb.ListSharedTenantFactsResponse{},
	}
	asked := func(kind string) bool { return slices.Contains(kinds, kind) }
	steps := []struct {
		run  bool
		read func() error
	}{
		{asked(factSignInAddress), func() error { return read.signInAddresses(ctx) }},
		{asked(factWallet), func() error { return read.wallets(ctx) }},
		{asked(factMailbox) || asked(factMailDomain), func() error { return read.mail(ctx, asked(factMailbox), asked(factMailDomain)) }},
		{asked(factRestreamHost), func() error { return read.restreamHosts(ctx, s) }},
	}
	for _, step := range steps {
		if !step.run {
			continue
		}
		if err := step.read(); err != nil {
			return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_shared_account_facts"), err,
				"Failed to read shared account facts", status.Error(codes.Internal, "failed to read shared account facts"))
		}
	}
	return read.out, nil
}

// AdminPreviewAccountBlock counts the existing tenants an account blocklist
// entry would match, by the same comparison enforcement uses. It changes
// nothing. Only platform-operator JWTs may call it.
func (s *CommodoreServer) AdminPreviewAccountBlock(ctx context.Context, req *commodorepb.AdminPreviewAccountBlockRequest) (*commodorepb.AdminPreviewAccountBlockResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	entryType, err := blocklist.ParseType(req.GetEntryType())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	value, err := blocklist.Normalize(entryType, req.GetValue())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	after, err := afterTenant(req.GetAfterTenantId())
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.GetLimit(), previewDefaultTenants, previewMaxTenants)
	q := commodoredb.New(s.dbFor(ctx))
	var row commodoredb.PreviewEmailBlockRow
	switch entryType {
	case blocklist.Email:
		row, err = q.PreviewEmailBlock(ctx, commodoredb.PreviewEmailBlockParams{Address: value, AfterTenantID: after, RowLimit: limit + 1})
	case blocklist.EmailDomain:
		var matched commodoredb.PreviewEmailDomainBlockRow
		matched, err = q.PreviewEmailDomainBlock(ctx, commodoredb.PreviewEmailDomainBlockParams{Domain: value, AfterTenantID: after, RowLimit: limit + 1})
		row = commodoredb.PreviewEmailBlockRow(matched)
	case blocklist.WalletAddress:
		var matched commodoredb.PreviewWalletBlockRow
		matched, err = q.PreviewWalletBlock(ctx, commodoredb.PreviewWalletBlockParams{ChainTypes: evmChainTypes(), Address: value, AfterTenantID: after, RowLimit: limit + 1})
		row = commodoredb.PreviewEmailBlockRow(matched)
	default:
		return nil, status.Error(codes.InvalidArgument, "entry_type must be email, email_domain or wallet_address")
	}
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_preview_account_block"), err,
			"Failed to preview a blocklist entry", status.Error(codes.Internal, "failed to preview the blocklist entry"))
	}
	out := &commodorepb.AdminPreviewAccountBlockResponse{Value: value, TenantCount: row.TenantCount, TenantIds: row.TenantIds}
	if len(out.TenantIds) > int(limit) {
		out.TenantIds, out.HasMore = out.TenantIds[:limit], true
	}
	return out, nil
}
