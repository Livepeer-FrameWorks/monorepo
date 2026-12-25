package blocklist

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

// Entry is one enforced entry as an enforcement point receives it.
type Entry struct {
	ID    string
	Type  Type
	Value string
}

// prefixIndex finds the network containing an address with one map lookup per
// distinct prefix length, so a match costs the same for one network or many.
type prefixIndex struct {
	ids  map[netip.Prefix]string
	bits []int // distinct prefix lengths, longest first
}

func (p *prefixIndex) add(prefix netip.Prefix, id string) {
	if _, exists := p.ids[prefix]; exists {
		return
	}
	p.ids[prefix] = id
	if !slices.Contains(p.bits, prefix.Bits()) {
		p.bits = append(p.bits, prefix.Bits())
		slices.SortFunc(p.bits, func(a, b int) int { return b - a })
	}
}

// Snapshot is an immutable set of network and host entries for matching at
// an enforcement point that caches the list.
type Snapshot struct {
	prefixes map[Type]*prefixIndex
	hosts    map[Type]map[string]string
}

// NewSnapshot indexes entries. Network entries that do not parse are skipped; a
// host entry without a canonical form still matches its own text.
func NewSnapshot(entries []Entry) *Snapshot {
	snapshot := &Snapshot{prefixes: map[Type]*prefixIndex{}, hosts: map[Type]map[string]string{}}
	for _, entry := range entries {
		switch entry.Type {
		case PublisherCIDR, SignupCIDR:
			prefix, err := ParsePrefix(entry.Value)
			if err != nil {
				continue
			}
			if snapshot.prefixes[entry.Type] == nil {
				snapshot.prefixes[entry.Type] = &prefixIndex{ids: map[netip.Prefix]string{}}
			}
			snapshot.prefixes[entry.Type].add(prefix, entry.ID)
		case TargetHost, ReferrerHost:
			host, err := normalizeHost(entry.Value)
			if err != nil {
				host = hostname.Comparable(entry.Value)
			}
			if snapshot.hosts[entry.Type] == nil {
				snapshot.hosts[entry.Type] = map[string]string{}
			}
			snapshot.hosts[entry.Type][host] = entry.ID
		}
	}
	return snapshot
}

// MatchAddress returns the ID of the entry of type t with the longest network
// containing address. An unparsable address matches nothing.
func (s *Snapshot) MatchAddress(t Type, address string) (string, bool) {
	if s == nil {
		return "", false
	}
	index := s.prefixes[t]
	if index == nil {
		return "", false
	}
	addr, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(address), "[]"))
	if err != nil {
		return "", false
	}
	addr = addr.Unmap().WithZone("")
	for _, bits := range index.bits {
		// Lengths beyond this address family do not apply.
		if prefix, prefixErr := addr.Prefix(bits); prefixErr == nil {
			if id, ok := index.ids[prefix]; ok {
				return id, true
			}
		}
	}
	return "", false
}

// MatchHost returns the ID of the entry of type t that host equals or is a
// subdomain of. A host that is not ASCII and has no canonical form is blocked
// without an ID while the type has any entry, because other software may read it
// as a blocked name.
func (s *Snapshot) MatchHost(t Type, host string) (string, bool) {
	if s == nil || host == "" {
		return "", false
	}
	hosts := s.hosts[t]
	if len(hosts) == 0 {
		return "", false
	}
	normalized, err := hostname.Normalize(host)
	if err != nil {
		normalized = hostname.Comparable(host)
	}
	if _, addrErr := netip.ParseAddr(normalized); addrErr == nil {
		id, ok := hosts[normalized]
		return id, ok
	}
	for _, suffix := range DomainSuffixes(normalized) {
		if id, ok := hosts[suffix]; ok {
			return id, true
		}
	}
	return "", err != nil && !hostname.IsASCII(host)
}

// Addresses returns the IP addresses among the host entries of type t, sorted.
func (s *Snapshot) Addresses(t Type) []string {
	if s == nil {
		return nil
	}
	var addresses []string
	for host := range s.hosts[t] {
		if _, err := netip.ParseAddr(host); err == nil {
			addresses = append(addresses, host)
		}
	}
	slices.Sort(addresses)
	return addresses
}

// Len is the number of indexed entries.
func (s *Snapshot) Len() int {
	if s == nil {
		return 0
	}
	n := 0
	for _, index := range s.prefixes {
		n += len(index.ids)
	}
	for _, hosts := range s.hosts {
		n += len(hosts)
	}
	return n
}
