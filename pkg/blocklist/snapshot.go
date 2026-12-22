package blocklist

import (
	"net/netip"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

// Entry is one enforced entry as an enforcement point receives it.
type Entry struct {
	ID    string
	Type  Type
	Value string
}

type prefixEntry struct {
	id     string
	prefix netip.Prefix
}

// Snapshot is an immutable set of network and host entries for matching at
// an enforcement point that caches the list.
type Snapshot struct {
	prefixes map[Type][]prefixEntry
	hosts    map[Type]map[string]string
}

// NewSnapshot indexes entries. Network entries that do not parse are skipped; a
// host entry without a canonical form still matches its own text.
func NewSnapshot(entries []Entry) *Snapshot {
	snapshot := &Snapshot{prefixes: map[Type][]prefixEntry{}, hosts: map[Type]map[string]string{}}
	for _, entry := range entries {
		switch entry.Type {
		case PublisherCIDR, SignupCIDR:
			prefix, err := ParsePrefix(entry.Value)
			if err != nil {
				continue
			}
			snapshot.prefixes[entry.Type] = append(snapshot.prefixes[entry.Type], prefixEntry{id: entry.ID, prefix: prefix})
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

// MatchAddress returns the ID of the entry of type t whose network contains
// address.
func (s *Snapshot) MatchAddress(t Type, address string) (string, bool) {
	if s == nil {
		return "", false
	}
	for _, entry := range s.prefixes[t] {
		if _, ok := AddressInPrefixes([]netip.Prefix{entry.prefix}, address); ok {
			return entry.id, true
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

// Len is the number of indexed entries.
func (s *Snapshot) Len() int {
	if s == nil {
		return 0
	}
	n := 0
	for _, entries := range s.prefixes {
		n += len(entries)
	}
	for _, hosts := range s.hosts {
		n += len(hosts)
	}
	return n
}
