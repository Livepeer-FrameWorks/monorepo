package grpc

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Kinds of facts Periscope owns.
const (
	factSignupNetwork    = "signup_network"
	factPublisherAddress = "publisher_address"
)

const (
	sharedFactDefaultTenants = 20
	sharedFactMaxTenants     = 500
	sharedFactMaxValues      = 100

	signupPreviewMaxNetworks    = 20000
	signupPreviewDefaultTenants = 1000
	signupPreviewMaxTenants     = 5000
)

var sharedAddressFactKinds = []string{factSignupNetwork, factPublisherAddress}

// signupPrefixesSQL reads each tenant's sign-up network: the address prefix of
// its earliest recorded sign-up, wallet link or sign-in. api_events keeps a
// year, so an older account reads by its earliest event still kept.
const signupPrefixesSQL = `
	SELECT tenant_id, argMin(ip, timestamp) AS prefix
	FROM (
		SELECT tenant_id, timestamp, JSONExtractString(details, 'ip_bucket') AS ip
		FROM periscope.api_events
		WHERE event_type IN ('auth_registered', 'wallet_linked', 'auth_login_succeeded')
	)
	WHERE ip != ''
	GROUP BY tenant_id`

// ListSharedAddressFacts answers which networks and addresses of one tenant
// other tenants used too, and how many did. Only platform-operator JWTs may
// call it.
func (s *PeriscopeServer) ListSharedAddressFacts(ctx context.Context, req *commonpb.ListSharedTenantFactsRequest) (*commonpb.ListSharedTenantFactsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	kinds := req.GetKinds()
	if len(kinds) == 0 {
		kinds = sharedAddressFactKinds
	}
	for _, kind := range kinds {
		if !slices.Contains(sharedAddressFactKinds, kind) {
			return nil, status.Errorf(codes.InvalidArgument, "kinds must be among %s", strings.Join(sharedAddressFactKinds, ", "))
		}
	}
	value := strings.TrimSpace(req.GetValue())
	if value != "" && len(req.GetKinds()) != 1 {
		return nil, status.Error(codes.InvalidArgument, "value needs exactly one kind")
	}
	after := uuid.Nil
	if raw := strings.TrimSpace(req.GetAfterTenantId()); raw != "" {
		if after, err = uuid.Parse(raw); err != nil {
			return nil, status.Error(codes.InvalidArgument, "after_tenant_id must be a UUID")
		}
	}
	limit := sharedFactDefaultTenants
	if req.GetLimit() > 0 {
		limit = min(int(req.GetLimit()), sharedFactMaxTenants)
	}
	until := time.Now().UTC()
	since := until.Add(-platformSignalsMaxWindow)
	if req.GetSince() != nil && req.GetSince().AsTime().After(since) {
		since = req.GetSince().AsTime().UTC()
	}

	out := &commonpb.ListSharedTenantFactsResponse{}
	read := func(kind, facts string, args ...any) error {
		return s.sharedAddressFacts(ctx, out, kind, facts, args, tenant.String(), value, after.String(), limit)
	}
	if slices.Contains(kinds, factSignupNetwork) {
		if err := read(factSignupNetwork, `SELECT tenant_id, prefix AS value FROM (`+signupPrefixesSQL+`)`); err != nil {
			return nil, err
		}
	}
	if slices.Contains(kinds, factPublisherAddress) {
		if err := read(factPublisherAddress, `SELECT DISTINCT tenant_id, host AS value FROM (`+platformIngestStartsSQL+`) WHERE host != ''`, since, until); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sharedAddressFacts reads the values the tenant holds in facts, a query of
// distinct (tenant_id, value) rows, that another tenant holds too.
func (s *PeriscopeServer) sharedAddressFacts(ctx context.Context, out *commonpb.ListSharedTenantFactsResponse, kind, facts string, factArgs []any, tenantID, value, after string, limit int) error {
	query := `
		WITH facts AS (` + facts + `)
		SELECT value, toUInt64(countIf(tenant_id != toUUID(?))) AS others,
			arrayStringConcat(arraySlice(arraySort(groupArrayIf(toString(tenant_id),
				tenant_id != toUUID(?) AND toString(tenant_id) > ?)), 1, ?), ',')
		FROM facts
		WHERE value IN (SELECT value FROM facts WHERE tenant_id = toUUID(?)) AND (? = '' OR value = ?)
		GROUP BY value
		HAVING others > 0
		ORDER BY others, value
		LIMIT ?`
	args := append(slices.Clone(factArgs), tenantID, tenantID, after, limit+1, tenantID, value, value, sharedFactMaxValues+1)
	var found []*commonpb.SharedTenantFact
	err := s.scanPlatformRows(ctx, "shared "+kind, query, func(rows *periscopequerydb.Rows) error {
		var others uint64
		var ids string
		fact := &commonpb.SharedTenantFact{Kind: kind}
		if err := rows.Scan(&fact.Value, &others, &ids); err != nil {
			return err
		}
		fact.OtherTenants, fact.TenantIds = int64(others), splitSignalList(ids) //nolint:gosec // a tenant count
		if len(fact.TenantIds) > limit {
			fact.TenantIds, fact.TenantIdsTruncated = fact.TenantIds[:limit], true
		}
		found = append(found, fact)
		return nil
	}, args...)
	if err != nil {
		return err
	}
	if len(found) > sharedFactMaxValues {
		found = found[:sharedFactMaxValues]
		out.TruncatedKinds = append(out.TruncatedKinds, kind)
	}
	out.Facts = append(out.Facts, found...)
	return nil
}

// PreviewSignupNetworks counts the existing tenants that signed up from the
// given networks. It changes nothing. Only platform-operator JWTs may call it.
func (s *PeriscopeServer) PreviewSignupNetworks(ctx context.Context, req *pb.PreviewSignupNetworksRequest) (*pb.PreviewSignupNetworksResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	if n := len(req.GetNetworks()); n == 0 || n > signupPreviewMaxNetworks {
		return nil, status.Errorf(codes.InvalidArgument, "networks must have 1..%d entries", signupPreviewMaxNetworks)
	}
	networks := make([]netip.Prefix, 0, len(req.GetNetworks()))
	for _, raw := range req.GetNetworks() {
		prefix, err := blocklist.ParsePrefix(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		networks = append(networks, prefix)
	}
	limit := signupPreviewDefaultTenants
	if req.GetLimit() > 0 {
		limit = min(int(req.GetLimit()), signupPreviewMaxTenants)
	}
	match := signupNetworkMatcher(networks)
	out := &pb.PreviewSignupNetworksResponse{}
	add := func(ids []string, id string) []string {
		if len(ids) == limit {
			out.TenantIdsTruncated = true
			return ids
		}
		return append(ids, id)
	}
	err := s.scanPlatformRows(ctx, "sign-up networks", `SELECT toString(tenant_id) AS id, prefix FROM (`+signupPrefixesSQL+`) ORDER BY id`, func(rows *periscopequerydb.Rows) error {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		recorded, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil //nolint:nilerr // a value that is no prefix records no network
		}
		out.RecordedTenants++
		switch covered, possible := match(recorded); {
		case covered:
			out.CoveredTenants++
			out.CoveredTenantIds = add(out.CoveredTenantIds, id)
		case possible:
			out.PossibleTenants++
			out.PossibleTenantIds = add(out.PossibleTenantIds, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// signupNetworkMatcher reports whether a recorded prefix lies inside one of
// the networks, and otherwise whether it contains one. It looks up masked
// prefixes instead of comparing every tenant with every network.
func signupNetworkMatcher(networks []netip.Prefix) func(netip.Prefix) (covered, possible bool) {
	whole := make(map[netip.Prefix]bool, len(networks))
	containing := make(map[netip.Prefix]bool, len(networks))
	for _, network := range networks {
		whole[network] = true
		bits := 48
		if network.Addr().Is4() {
			bits = 24
		}
		if network.Bits() > bits {
			containing[netip.PrefixFrom(network.Addr(), bits).Masked()] = true
		}
	}
	return func(recorded netip.Prefix) (bool, bool) {
		for bits := recorded.Bits(); bits >= 0; bits-- {
			if whole[netip.PrefixFrom(recorded.Addr(), bits).Masked()] {
				return true, false
			}
		}
		return false, containing[recorded.Masked()]
	}
}
