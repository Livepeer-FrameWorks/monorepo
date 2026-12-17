package inventory

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	fwsops "frameworks/cli/pkg/sops"
	"gopkg.in/yaml.v3"
)

// HostDNS overrides the managed resolver defaults. A dedicated networkd
// interface is optional. Custom servers never inherit public fallbacks.
type HostDNS struct {
	Interface       string   `yaml:"interface,omitempty" json:"interface,omitempty"`
	Servers         []string `yaml:"servers,omitempty" json:"servers,omitempty"`
	FallbackServers []string `yaml:"fallback_servers,omitempty" json:"fallback_servers,omitempty"`
}

var dnsInterface = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

// Addresses expands public provider names without changing the source manifest.
func (d HostDNS) Addresses() HostDNS {
	d.Servers = slices.Clone(d.Servers)
	d.FallbackServers = slices.Clone(d.FallbackServers)
	for _, group := range [][]string{d.Servers, d.FallbackServers} {
		for i, server := range group {
			switch server {
			case "cloudflare":
				group[i] = "1.1.1.1"
			case "google":
				group[i] = "8.8.8.8"
			case "quad9":
				group[i] = "9.9.9.9"
			}
		}
	}
	return d
}

func (d HostDNS) Validate() error {
	d = d.Addresses()
	if d.Interface != "" && (!dnsInterface.MatchString(d.Interface) || d.Interface == "lo" || d.Interface == "wg0") {
		return fmt.Errorf("invalid public interface %q", d.Interface)
	}
	if d.Interface != "" && d.Servers == nil && d.FallbackServers == nil {
		return nil
	}
	if len(d.Servers) < 2 {
		return fmt.Errorf("specify at least two distinct DNS servers")
	}
	seen := make(map[netip.Addr]bool)
	for _, group := range [][]string{d.Servers, d.FallbackServers} {
		for _, raw := range group {
			addr, err := netip.ParseAddr(raw)
			if err != nil || !addr.IsGlobalUnicast() || addr.Zone() != "" || addr.Is4In6() || seen[addr] {
				return fmt.Errorf("invalid or duplicate DNS server %q", raw)
			}
			seen[addr] = true
		}
	}
	return nil
}

// A shared network inventory can contain only DHCP reservations. SOPS leaves
// mapping keys visible, so readers without a DNS policy need no decryption key.
func encryptedEdgeDNS(path, ageKeyFile string) (map[string]HostDNS, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fields map[string]yaml.Node
	if parseErr := yaml.Unmarshal(data, &fields); parseErr != nil {
		return nil, fmt.Errorf("%s: %w", path, parseErr)
	}
	if _, ok := fields["edge_dns"]; !ok {
		return nil, nil
	}
	if !fwsops.IsEncryptedYAML(data) {
		return nil, fmt.Errorf("%s: edge_dns requires SOPS encryption", path)
	}
	plain, err := fwsops.DecryptData(data, "yaml", ageKeyFile)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", path, err)
	}
	var network struct {
		DNS   map[string]HostDNS   `yaml:"edge_dns"`
		Other map[string]yaml.Node `yaml:",inline"`
	}
	if parseErr := strictUnmarshal(plain, &network); parseErr != nil {
		return nil, fmt.Errorf("%s: %w", path, parseErr)
	}
	return network.DNS, nil
}

// Read the per-edge sidecars used by the first v0.3.20 candidate.
func (m *EdgeManifest) loadDNS(path, ageKeyFile string) error {
	file := filepath.Join(filepath.Dir(path), "network.enc.yaml")
	policies, err := encryptedEdgeDNS(file, ageKeyFile)
	if err != nil {
		return err
	}
	standalone := strings.TrimSuffix(path, filepath.Ext(path)) + ".dns.yaml"
	data, err := os.ReadFile(standalone)
	switch {
	case err == nil:
		if policies != nil {
			return fmt.Errorf("edge DNS policy declared in both %s and %s", file, standalone)
		}
		file = standalone
		if parseErr := strictUnmarshal(data, &policies); parseErr != nil {
			return fmt.Errorf("%s: %w", file, parseErr)
		}
	case !os.IsNotExist(err):
		return err
	}
	for name, policy := range policies {
		if policy.Interface == "" || len(policy.Servers) < 2 {
			return fmt.Errorf("%s: node %q requires interface and servers", file, name)
		}
		if validateErr := policy.Validate(); validateErr != nil {
			return fmt.Errorf("%s: node %q: %w", file, name, validateErr)
		}
		matches := 0
		for i := range m.Nodes {
			if m.Nodes[i].Name == name {
				if m.Nodes[i].DNS != nil {
					return fmt.Errorf("edge %q has both inline and sidecar DNS policy", name)
				}
				m.Nodes[i].DNS = &policy
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: expected exactly one edge named %q, found %d", file, name, matches)
		}
	}
	return nil
}
