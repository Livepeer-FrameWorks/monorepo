// Package noderelay decides and enforces which addresses one media node may
// use to connect to another.
//
// A node reports its own address, so the address alone never shows whose
// network it leads into. Private addresses are only used between clusters that
// trusted facts show to be under the same control. Every other connection may
// only use a public address, checked on the address that is connected to.
package noderelay

import "strings"

const classPlatformOfficial = "platform_official"

// ClusterFacts holds what a trusted source says about a node's cluster. The
// cluster must come from the node's authenticated registration, or from the
// trusted cell that controls it, and never from what the node reports.
type ClusterFacts struct {
	ID            string
	OwnerTenantID string
	Class         string
	// Official is the cluster's is_platform_official flag. It only counts while
	// OfficialKnown is set.
	Official bool
	// OfficialKnown reports that Official comes from a list that is still
	// fresh. Callers leave it unset when that list is stale or missing.
	OfficialKnown bool
}

// PrivateAddressesAllowed reports whether a node in one cluster may use a
// private address to connect to a node in the other. The clusters must have
// the same owner, or both must be confirmed platform clusters. Missing facts,
// and a platform flag on a cluster with another class, allow nothing.
func PrivateAddressesAllowed(source, dest ClusterFacts) bool {
	source, dest = source.canonical(), dest.canonical()
	if source.ID == "" || dest.ID == "" || source.contradictory() || dest.contradictory() {
		return false
	}
	if source.OwnerTenantID != "" && source.OwnerTenantID == dest.OwnerTenantID {
		return true
	}
	return source.platform() && dest.platform()
}

func (f ClusterFacts) canonical() ClusterFacts {
	f.ID, f.OwnerTenantID, f.Class = canonicalID(f.ID), canonicalID(f.OwnerTenantID), canonicalID(f.Class)
	return f
}

func (f ClusterFacts) contradictory() bool {
	return f.OfficialKnown && f.Official && f.Class != "" && f.Class != classPlatformOfficial
}

func (f ClusterFacts) platform() bool {
	return f.OfficialKnown && f.Official && f.Class == classPlatformOfficial
}

func canonicalID(id string) string { return strings.ToLower(strings.TrimSpace(id)) }
