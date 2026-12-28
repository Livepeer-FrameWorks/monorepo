package main

import (
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/state"
)

// erasureNodes returns the cluster of every edge node that can have media of
// this cell: the nodes the inventory lists, connected or not, and the nodes that
// are connected although the inventory does not list them.
func erasureNodes(membership *balancer.PlacementMembership) (map[string]string, error) {
	nodes, err := membership.Nodes()
	if err != nil {
		return nil, err
	}
	for _, node := range state.DefaultManager().GetAllNodesSnapshot().Nodes {
		if nodes[node.NodeID] == "" {
			nodes[node.NodeID] = node.ClusterID
		}
	}
	return nodes, nil
}
