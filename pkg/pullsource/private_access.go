package pullsource

import "strings"

const (
	classTenantPrivate = "tenant_private"
	classMarketplace   = "third_party_marketplace"
)

// PrivateSourceAllowed reports whether a stream's tenant may use private
// sources on a cluster. allowPrivate is the cluster's
// allow_private_pull_sources flag, the owner's permission to use the cluster's
// network. It is always required: cluster membership does not prove who runs a
// node, so ownership alone never opens the network the node is in.
//
//   - The cluster's owner is allowed on a cluster of any class.
//   - Another tenant is allowed only on tenant_private and
//     third_party_marketplace clusters.
//   - A missing stream tenant or owner is refused.
//
// The caller must already have checked that the tenant has access to the
// cluster; this function never grants it.
func PrivateSourceAllowed(streamTenantID, ownerTenantID, clusterClass string, allowPrivate bool) bool {
	tenant, owner := canonicalID(streamTenantID), canonicalID(ownerTenantID)
	if tenant == "" || owner == "" || !allowPrivate {
		return false
	}
	if tenant == owner {
		return true
	}
	class := canonicalID(clusterClass)
	return class == classTenantPrivate || class == classMarketplace
}

func canonicalID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// Cluster holds a media cluster's facts for deciding private-source use.
type Cluster struct {
	ID                      string
	OwnerTenantID           string
	Class                   string
	PlatformOfficial        bool
	AllowPrivatePullSources bool
}

// AllowsPrivateSources applies PrivateSourceAllowed to the cluster. A
// platform-official cluster with a customer class contradicts itself and is
// refused for every tenant.
func (c Cluster) AllowsPrivateSources(streamTenantID string) bool {
	class := canonicalID(c.Class)
	if c.PlatformOfficial && class != "" && class != "platform_official" {
		return false
	}
	return PrivateSourceAllowed(streamTenantID, c.OwnerTenantID, class, c.AllowPrivatePullSources)
}

// CapabilitiesFor returns what the clusters allow the stream's tenant.
func CapabilitiesFor(streamTenantID string, clusters []Cluster) []ClusterCapability {
	out := make([]ClusterCapability, 0, len(clusters))
	for _, c := range clusters {
		out = append(out, ClusterCapability{ID: c.ID, AllowPrivatePullSources: c.AllowsPrivateSources(streamTenantID)})
	}
	return out
}
