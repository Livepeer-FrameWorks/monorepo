package blocklist

import (
	"net/netip"
	"strings"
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

// NewSnapshot indexes entries. Entries whose value does not parse for their
// type are skipped.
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
				continue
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
// subdomain of.
func (s *Snapshot) MatchHost(t Type, host string) (string, bool) {
	if s == nil || host == "" {
		return "", false
	}
	hosts := s.hosts[t]
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		id, ok := hosts[addr.Unmap().WithZone("").String()]
		return id, ok
	}
	for _, suffix := range DomainSuffixes(host) {
		if id, ok := hosts[suffix]; ok {
			return id, true
		}
	}
	return "", false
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
