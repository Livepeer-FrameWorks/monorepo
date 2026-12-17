package inventory

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	fwsops "frameworks/cli/pkg/sops"
	"gopkg.in/yaml.v3"
)

// EdgeDNS is scoped to one networkd link. Other links may carry private DNS.
type EdgeDNS struct {
	Interface string   `yaml:"interface" json:"interface"`
	Servers   []string `yaml:"servers" json:"servers"`
}

var edgeInterface = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

func (d EdgeDNS) Validate() error {
	if !edgeInterface.MatchString(d.Interface) || d.Interface == "lo" {
		return fmt.Errorf("invalid public interface %q", d.Interface)
	}
	if len(d.Servers) < 2 {
		return fmt.Errorf("specify at least two distinct DNS servers")
	}
	seen := make(map[netip.Addr]bool)
	for _, raw := range d.Servers {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.IsGlobalUnicast() || addr.Zone() != "" || addr.Is4In6() || seen[addr] {
			return fmt.Errorf("invalid or duplicate DNS server %q", raw)
		}
		seen[addr] = true
	}
	return nil
}

// A shared network inventory can contain only DHCP reservations. SOPS leaves
// mapping keys visible, so readers without a DNS policy need no decryption key.
func encryptedEdgeDNS(path, ageKeyFile string) (map[string]EdgeDNS, error) {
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
		DNS   map[string]EdgeDNS   `yaml:"edge_dns"`
		Other map[string]yaml.Node `yaml:",inline"`
	}
	if parseErr := strictUnmarshal(plain, &network); parseErr != nil {
		return nil, fmt.Errorf("%s: %w", path, parseErr)
	}
	return network.DNS, nil
}

// Keep host policy separate from the strict edge inventory read by older CLIs.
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
		if validateErr := policy.Validate(); validateErr != nil {
			return fmt.Errorf("%s: node %q: %w", file, name, validateErr)
		}
		matches := 0
		for i := range m.Nodes {
			if m.Nodes[i].Name == name {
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
