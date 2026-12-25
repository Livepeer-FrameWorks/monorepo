package bootstrap

import (
	"context"
	"fmt"
	"slices"

	"frameworks/api_tenants/internal/database/quartermasterdb"
)

// ReconcileMachineServices stores which platform services each node of the file
// runs. Quartermaster and Navigator refuse a platform service that is not on
// its machine's list; an empty list refuses nothing.
func ReconcileMachineServices(ctx context.Context, exec DBTX, nodes []Node, machines []MachineServices) (Result, error) {
	services := make(map[string][]string, len(machines))
	for _, machine := range machines {
		list := slices.Clone(machine.Services)
		slices.Sort(list)
		services[machine.NodeID] = slices.Compact(list)
	}
	res := Result{}
	queries := quartermasterdb.New(exec)
	for _, node := range nodes {
		list := services[node.ID]
		if list == nil {
			list = []string{}
		}
		changed, err := queries.SetNodePlatformServices(ctx, quartermasterdb.SetNodePlatformServicesParams{
			NodeID: node.ID, PlatformServices: list,
		})
		if err != nil {
			return Result{}, fmt.Errorf("node %q: %w", node.ID, err)
		}
		if changed > 0 {
			res.Updated = append(res.Updated, node.ID)
		} else {
			res.Noop = append(res.Noop, node.ID)
		}
	}
	return res, nil
}
