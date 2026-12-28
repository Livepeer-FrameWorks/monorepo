package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"frameworks/api_tenants/internal/database/quartermasterdb"
)

// ReconcileIngress reconciles TLS bundles first (sites reference them via FK),
// then ingress sites. Stable key on both is the manifest-supplied ID.
func ReconcileIngress(ctx context.Context, exec DBTX, ingress IngressSection) (Result, error) {
	if exec == nil {
		return Result{}, errors.New("ReconcileIngress: nil executor")
	}

	res := Result{}
	if err := reconcileTLSBundles(ctx, exec, ingress.TLSBundles, &res); err != nil {
		return Result{}, err
	}
	if err := reconcileIngressSites(ctx, exec, ingress.Sites, &res); err != nil {
		return Result{}, err
	}
	return res, nil
}

func validateTLSBundle(b TLSBundle) error {
	if b.ID == "" {
		return errors.New("tls_bundle id required")
	}
	if b.ClusterID == "" {
		return fmt.Errorf("tls_bundle %q: cluster_id required", b.ID)
	}
	if len(b.Domains) == 0 {
		return fmt.Errorf("tls_bundle %q: domains required", b.ID)
	}
	if b.Email == "" {
		return fmt.Errorf("tls_bundle %q: email required", b.ID)
	}
	return nil
}

func reconcileTLSBundles(ctx context.Context, exec DBTX, bundles []TLSBundle, res *Result) error {
	ids := make([]string, 0, len(bundles))
	for _, b := range bundles {
		if err := validateTLSBundle(b); err != nil {
			return err
		}
		if slices.Contains(ids, b.ID) {
			return fmt.Errorf("tls_bundle id %q duplicated", b.ID)
		}
		ids = append(ids, b.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	queries := quartermasterdb.New(exec)
	rows, err := queries.ListBootstrapTLSBundles(ctx, ids)
	if err != nil {
		return fmt.Errorf("probe tls_bundles: %w", err)
	}
	current := make(map[string]quartermasterdb.ListBootstrapTLSBundlesRow, len(rows))
	for _, row := range rows {
		current[row.BundleID] = row
	}

	var inserts quartermasterdb.InsertBootstrapTLSBundlesParams
	var updates quartermasterdb.UpdateBootstrapTLSBundlesParams
	for _, b := range bundles {
		key := "tls_bundle:" + b.ID
		domainsJSON, err := marshalSortedDomains(b.Domains)
		if err != nil {
			return fmt.Errorf("tls_bundle %q: encode domains: %w", b.ID, err)
		}
		issuer := b.Issuer
		if issuer == "" {
			issuer = "navigator"
		}
		row, exists := current[b.ID]
		switch {
		case !exists:
			inserts.BundleIds = append(inserts.BundleIds, b.ID)
			inserts.ClusterIds = append(inserts.ClusterIds, b.ClusterID)
			inserts.Domains = append(inserts.Domains, domainsJSON)
			inserts.Issuers = append(inserts.Issuers, issuer)
			inserts.Emails = append(inserts.Emails, b.Email)
			res.Created = append(res.Created, key)
		case row.ClusterID != b.ClusterID:
			return fmt.Errorf("tls_bundle %q: cluster_id drift: db=%q desired=%q (stable; refusing rewrite)", b.ID, row.ClusterID, b.ClusterID)
		case jsonArrayEq(row.Domains, domainsJSON) && row.Issuer == issuer && row.Email == b.Email:
			res.Noop = append(res.Noop, key)
		default:
			updates.BundleIds = append(updates.BundleIds, b.ID)
			updates.Domains = append(updates.Domains, domainsJSON)
			updates.Issuers = append(updates.Issuers, issuer)
			updates.Emails = append(updates.Emails, b.Email)
			res.Updated = append(res.Updated, key)
		}
	}
	if len(inserts.BundleIds) > 0 {
		if err := queries.InsertBootstrapTLSBundles(ctx, inserts); err != nil {
			return fmt.Errorf("insert tls_bundles %v: %w", inserts.BundleIds, err)
		}
	}
	if len(updates.BundleIds) > 0 {
		if err := queries.UpdateBootstrapTLSBundles(ctx, updates); err != nil {
			return fmt.Errorf("update tls_bundles %v: %w", updates.BundleIds, err)
		}
	}
	return nil
}

func validateIngressSite(s IngressSite) error {
	if s.ID == "" {
		return errors.New("ingress_site id required")
	}
	if s.ClusterID == "" {
		return fmt.Errorf("ingress_site %q: cluster_id required", s.ID)
	}
	if s.NodeID == "" {
		return fmt.Errorf("ingress_site %q: node_id required", s.ID)
	}
	if len(s.Domains) == 0 {
		return fmt.Errorf("ingress_site %q: domains required", s.ID)
	}
	if s.TLSBundleID == "" {
		return fmt.Errorf("ingress_site %q: tls_bundle_id required", s.ID)
	}
	if s.Kind == "" {
		return fmt.Errorf("ingress_site %q: kind required", s.ID)
	}
	if s.Upstream.Host == "" || s.Upstream.Port == 0 {
		return fmt.Errorf("ingress_site %q: upstream host:port required", s.ID)
	}
	return nil
}

func reconcileIngressSites(ctx context.Context, exec DBTX, sites []IngressSite, res *Result) error {
	ids := make([]string, 0, len(sites))
	for _, s := range sites {
		if err := validateIngressSite(s); err != nil {
			return err
		}
		if slices.Contains(ids, s.ID) {
			return fmt.Errorf("ingress_site id %q duplicated", s.ID)
		}
		ids = append(ids, s.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	queries := quartermasterdb.New(exec)
	rows, err := queries.ListBootstrapIngressSites(ctx, ids)
	if err != nil {
		return fmt.Errorf("probe ingress_sites: %w", err)
	}
	current := make(map[string]quartermasterdb.ListBootstrapIngressSitesRow, len(rows))
	for _, row := range rows {
		current[row.SiteID] = row
	}

	var inserts quartermasterdb.InsertBootstrapIngressSitesParams
	var updates quartermasterdb.UpdateBootstrapIngressSitesParams
	for _, s := range sites {
		key := "ingress_site:" + s.ID
		domainsJSON, err := marshalSortedDomains(s.Domains)
		if err != nil {
			return fmt.Errorf("ingress_site %q: encode domains: %w", s.ID, err)
		}
		upstream := s.Upstream.Host + ":" + strconv.Itoa(s.Upstream.Port)
		row, exists := current[s.ID]
		switch {
		case !exists:
			inserts.SiteIds = append(inserts.SiteIds, s.ID)
			inserts.ClusterIds = append(inserts.ClusterIds, s.ClusterID)
			inserts.NodeIds = append(inserts.NodeIds, s.NodeID)
			inserts.Domains = append(inserts.Domains, domainsJSON)
			inserts.TlsBundleIds = append(inserts.TlsBundleIds, s.TLSBundleID)
			inserts.Kinds = append(inserts.Kinds, s.Kind)
			inserts.Upstreams = append(inserts.Upstreams, upstream)
			res.Created = append(res.Created, key)
		case row.ClusterID != s.ClusterID:
			return fmt.Errorf("ingress_site %q: cluster_id drift: db=%q desired=%q (stable; refusing rewrite)", s.ID, row.ClusterID, s.ClusterID)
		case row.NodeID != s.NodeID:
			return fmt.Errorf("ingress_site %q: node_id drift: db=%q desired=%q (stable; refusing rewrite)", s.ID, row.NodeID, s.NodeID)
		case jsonArrayEq(row.Domains, domainsJSON) && row.TlsBundleID == s.TLSBundleID && row.Kind == s.Kind && row.Upstream == upstream:
			res.Noop = append(res.Noop, key)
		default:
			updates.SiteIds = append(updates.SiteIds, s.ID)
			updates.Domains = append(updates.Domains, domainsJSON)
			updates.TlsBundleIds = append(updates.TlsBundleIds, s.TLSBundleID)
			updates.Kinds = append(updates.Kinds, s.Kind)
			updates.Upstreams = append(updates.Upstreams, upstream)
			res.Updated = append(res.Updated, key)
		}
	}
	if len(inserts.SiteIds) > 0 {
		if err := queries.InsertBootstrapIngressSites(ctx, inserts); err != nil {
			return fmt.Errorf("insert ingress_sites %v: %w", inserts.SiteIds, err)
		}
	}
	if len(updates.SiteIds) > 0 {
		if err := queries.UpdateBootstrapIngressSites(ctx, updates); err != nil {
			return fmt.Errorf("update ingress_sites %v: %w", updates.SiteIds, err)
		}
	}
	return nil
}

// marshalSortedDomains returns a canonical JSON array of domain names so the
// stored representation is order-stable and the noop check survives reorder.
func marshalSortedDomains(domains []string) (string, error) {
	out := make([]string, len(domains))
	copy(out, domains)
	sort.Strings(out)
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// jsonArrayEq compares two JSON-array strings by re-decoding and string-sorting.
// The DB may return whitespace-normalized JSON; canonicalizing avoids spurious
// noop misses.
func jsonArrayEq(a, b string) bool {
	var aa, bb []string
	if err := json.Unmarshal([]byte(a), &aa); err != nil {
		return a == b
	}
	if err := json.Unmarshal([]byte(b), &bb); err != nil {
		return a == b
	}
	sort.Strings(aa)
	sort.Strings(bb)
	if len(aa) != len(bb) {
		return false
	}
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}
