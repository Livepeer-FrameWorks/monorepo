package bootstrap

import (
	"slices"
	"strings"

	"frameworks/cli/pkg/clusterderive"
	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// deriveMachineServices lists the platform services of every mesh machine.
// Every one of them runs Privateer, so a machine with only a database has a
// list too.
//
// A machine gets no list when Quartermaster cannot recognize it: a container on
// Quartermaster's own host reaches it from the container's address, and a
// Quartermaster in a container can see its host at the container gateway's
// address. Quartermaster accepts any service from a machine without a list.
func deriveMachineServices(d *Derived, m *inventory.Manifest) {
	if m.WireGuard == nil || !m.WireGuard.Enabled {
		return
	}
	services := map[string][]string{}
	hostsQuartermaster, registersFromContainer := map[string]bool{}, map[string]bool{}
	for _, svcMap := range []map[string]inventory.ServiceConfig{m.Services, m.Interfaces, m.Observability} {
		for name, svc := range svcMap {
			if !svc.Enabled {
				continue
			}
			for _, id := range platformServiceNames(name, svc) {
				for _, host := range serviceHostKeys(svc) {
					services[host] = append(services[host], id)
					hostsQuartermaster[host] = hostsQuartermaster[host] || id == "quartermaster"
					registersFromContainer[host] = registersFromContainer[host] || (servicedefs.RegistersItself(id) && svc.Mode != "native")
				}
			}
		}
	}
	for _, node := range d.Quartermaster.Nodes {
		if node.WireGuard.IP == "" || (hostsQuartermaster[node.ID] && registersFromContainer[node.ID]) {
			continue
		}
		list := append(services[node.ID], "privateer")
		slices.Sort(list)
		d.MachineServices = append(d.MachineServices, MachineServices{NodeID: node.ID, Services: slices.Compact(list)})
	}
	slices.SortFunc(d.MachineServices, func(a, b MachineServices) int { return strings.Compare(a.NodeID, b.NodeID) })
}

// platformServiceNames returns the platform services a manifest entry runs. An
// entry such as foghorn-eu names its service in deploy.
func platformServiceNames(name string, svc inventory.ServiceConfig) []string {
	names := []string{name, strings.TrimSpace(svc.Deploy)}
	if publicType, ok := clusterderive.ManifestServiceType(name, svc); ok {
		names = append(names, publicType)
	}
	return slices.DeleteFunc(names, func(id string) bool { return !servicedefs.IsPlatformService(id) })
}
