package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
)

// declarePrivateClusterTLS asks Navigator for a tenant-owned cluster's public
// certificate, once a machine holds a valid enrollment token for it. Creating
// a cluster alone never spends a certificate. The machine cannot enroll first:
// it connects to foghorn.<cluster>, whose name this certificate covers.
func (s *QuartermasterServer) declarePrivateClusterTLS(ctx context.Context, queries *quartermasterdb.Queries, clusterID string) error {
	baseURL, err := queries.GetUndeclaredPrivateClusterBaseURL(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	rootDomain := dns.NormalizeDomainScope(baseURL)
	if rootDomain == "" {
		return errors.New("cluster has no public root domain")
	}
	slug := dns.SanitizeLabel(clusterID)
	domains, err := marshalStringSliceJSON([]string{slug + "." + rootDomain, "*." + slug + "." + rootDomain})
	if err != nil {
		return err
	}
	return queries.DeclareClusterTLSBundle(ctx, quartermasterdb.DeclareClusterTLSBundleParams{
		BundleID: "cluster:" + slug, ClusterID: clusterID, Domains: *domains,
	})
}
