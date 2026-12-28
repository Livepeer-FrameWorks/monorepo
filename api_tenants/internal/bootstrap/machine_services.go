package bootstrap

import (
	"context"
	"encoding/json"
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
	if len(nodes) == 0 {
		return Result{}, nil
	}
	var params quartermasterdb.SetNodesPlatformServicesParams
	for _, node := range nodes {
		list := services[node.ID]
		if list == nil {
			list = []string{}
		}
		encoded, err := json.Marshal(list)
		if err != nil {
			return Result{}, fmt.Errorf("node %q: encode services: %w", node.ID, err)
		}
		params.NodeIds = append(params.NodeIds, node.ID)
		params.Services = append(params.Services, string(encoded))
	}
	changed, err := quartermasterdb.New(exec).SetNodesPlatformServices(ctx, params)
	if err != nil {
		return Result{}, fmt.Errorf("set platform services: %w", err)
	}
	res := Result{}
	for _, node := range nodes {
		if slices.Contains(changed, node.ID) {
			res.Updated = append(res.Updated, node.ID)
		} else {
			res.Noop = append(res.Noop, node.ID)
		}
	}
	return res, nil
}
