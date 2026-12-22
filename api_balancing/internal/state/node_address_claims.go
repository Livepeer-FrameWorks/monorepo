package state

import (
	"net"
	"net/netip"
)

// AddressClaim classifies the IP literal in a node's reported base URL against
// the address its control connection comes from.
type AddressClaim string

const (
	AddressClaimPeer  AddressClaim = "peer"
	AddressClaimOther AddressClaim = "other"
	// AddressClaimOtherFamily: one address is IPv4 and the other IPv6, as on a
	// dual-stack host, so they cannot be compared.
	AddressClaimOtherFamily AddressClaim = "other_family"
	AddressClaimNotPublic   AddressClaim = "not_public"
	// AddressClaimPeerUnknown: the node is not connected to this replica. Peer
	// addresses are not replicated.
	AddressClaimPeerUnknown AddressClaim = "peer_unknown"
)

// AddressClaims lists every classification.
var AddressClaims = []AddressClaim{AddressClaimPeer, AddressClaimOther, AddressClaimOtherFamily, AddressClaimNotPublic, AddressClaimPeerUnknown}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// NodeAddressClaims classifies every node whose base URL is an IP literal, the
// only form published to DNS from a node report.
func (sm *StreamStateManager) NodeAddressClaims() map[string]AddressClaim {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	claims := make(map[string]AddressClaim)
	for id, n := range sm.nodes {
		if n == nil {
			continue
		}
		if ip, err := netip.ParseAddr(extractIPFromBaseURL(n.BaseURL)); err == nil {
			claims[id] = classifyAddressClaim(ip.Unmap(), n.BinHost)
		}
	}
	return claims
}

func classifyAddressClaim(claimed netip.Addr, peerHost [16]byte) AddressClaim {
	if !claimed.IsGlobalUnicast() || claimed.IsPrivate() || sharedAddressSpace.Contains(claimed) {
		return AddressClaimNotPublic
	}
	if !KnownHost(peerHost) {
		return AddressClaimPeerUnknown
	}
	peer := netip.AddrFrom16(peerHost).Unmap()
	switch {
	case peer == claimed:
		return AddressClaimPeer
	case peer.Is4() != claimed.Is4():
		return AddressClaimOtherFamily
	}
	return AddressClaimOther
}

// NodeHasClientIP reports whether clientIP is an address of nodeID's own base
// URL. It reads only that node, so no other node's report changes the answer.
// An FQDN whose cached addresses expired is looked up once, within the cache's
// timeout.
func (sm *StreamStateManager) NodeHasClientIP(nodeID, clientIP string) bool {
	ip := net.ParseIP(clientIP)
	if ip == nil || ip.IsUnspecified() {
		return false
	}
	sm.mu.RLock()
	baseURL := ""
	if n := sm.nodes[nodeID]; n != nil {
		baseURL = n.BaseURL
	}
	sm.mu.RUnlock()
	host := hostFromBaseURL(baseURL)
	if host == "" {
		return false
	}
	if literal := net.ParseIP(host); literal != nil {
		return literal.Equal(ip)
	}
	addrs, fresh := nodeHostAddrs.cached(host)
	if addrMatches(addrs, ip) {
		return true
	}
	return !fresh && addrMatches(nodeHostAddrs.resolve(host), ip)
}

// NodeIDsOfTenant returns the nodes enrolled for tenantID.
func (sm *StreamStateManager) NodeIDsOfTenant(tenantID string) []string {
	if tenantID == "" {
		return nil
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var ids []string
	for id, n := range sm.nodes {
		if n != nil && n.TenantID == tenantID {
			ids = append(ids, id)
		}
	}
	return ids
}

// NodeTenantIDs returns the distinct tenants nodes are enrolled for.
func (sm *StreamStateManager) NodeTenantIDs() []string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	seen := make(map[string]struct{})
	for _, n := range sm.nodes {
		if n != nil && n.TenantID != "" {
			seen[n.TenantID] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}
