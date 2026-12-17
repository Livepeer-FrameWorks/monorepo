package cmd

import (
	"fmt"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

func newEdgeDNSCmd() *cobra.Command {
	var path, node, key, age string
	var write bool
	cmd := &cobra.Command{
		Use:     "dns",
		Short:   "Check or apply one edge's public networkd resolvers without restarting media",
		Example: "  frameworks edge dns --manifest edge.yaml --node edge-eu-1 [--write]",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if path == "" || node == "" {
				return fmt.Errorf("--manifest and --node are required")
			}
			m, err := inventory.LoadEdgeWithHosts(path, age)
			if err != nil {
				return err
			}
			for _, n := range m.Nodes {
				if n.Name != node {
					continue
				}
				if n.DNS == nil {
					return fmt.Errorf("no DNS policy for %s in the edge inventory", node)
				}
				host := sshTargetToHost(n.SSH)
				host.Name = n.Name
				pool := fwssh.NewPool(30*time.Second, key)
				defer pool.Close()
				fmt.Fprintf(cmd.OutOrStdout(), "Edge %s interface %s DNS %v (write=%t)\n", node, n.DNS.Interface, n.DNS.Servers, write)
				return provisioner.NewEdgeProvisioner(pool).ConfigureDNS(cmd.Context(), host, *n.DNS, write)
			}
			return fmt.Errorf("edge %q not found in %s", node, path)
		},
	}
	cmd.Flags().StringVar(&path, "manifest", "", "Edge inventory with adjacent network.enc.yaml or <manifest-stem>.dns.yaml")
	cmd.Flags().StringVar(&node, "node", "", "Exact node name")
	cmd.Flags().StringVar(&key, "ssh-key", "", "SSH private key path")
	cmd.Flags().StringVar(&age, "age-key", "", "SOPS age key file")
	cmd.Flags().BoolVar(&write, "write", false, "Persist and activate the resolver policy (default checks only)")
	return cmd
}
