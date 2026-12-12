package cmd

import "fmt"

type hostInventoryDiffReport struct {
	PreviousCollectedAt string                  `json:"previous_collected_at"`
	Hosts               []hostInventoryHostDiff `json:"hosts"`
}

// hostInventoryHostDiff lists what one host has now that the earlier
// snapshot did not. Processes are compared by user and program (PIDs and
// arguments change), files by path and content hash.
type hostInventoryHostDiff struct {
	Host             string   `json:"host"`
	NotInPrevious    bool     `json:"not_in_previous,omitempty"`
	NewProcesses     []string `json:"new_processes,omitempty"`
	NewListeners     []string `json:"new_listeners,omitempty"`
	NewOutboundPeers []string `json:"new_outbound_peers,omitempty"`
	NewFiles         []string `json:"new_files,omitempty"`
	NewMistStreams   []string `json:"new_mist_streams,omitempty"`
	PlatformChanges  []string `json:"platform_changes,omitempty"`
	UnitChanges      []string `json:"unit_changes,omitempty"`
	ContainerChanges []string `json:"container_changes,omitempty"`
}

func (d hostInventoryHostDiff) empty() bool {
	return len(d.NewProcesses)+len(d.NewListeners)+len(d.NewOutboundPeers)+len(d.NewFiles)+len(d.NewMistStreams)+
		len(d.PlatformChanges)+len(d.UnitChanges)+len(d.ContainerChanges) == 0
}

func inventoryWorkloadChanges(old, current hostInventory) (platform, units, containers []string) {
	if old.Platform != nil && current.Platform != nil && *old.Platform != *current.Platform {
		platform = []string{old.Platform.description() + " -> " + current.Platform.description()}
	}
	before := map[string]hostInventoryUnit{}
	for _, u := range old.Units {
		before[u.Name] = u
	}
	for _, u := range current.Units {
		if v, ok := before[u.Name]; ok && (v.Active != u.Active || v.Sub != u.Sub || v.Restarts != u.Restarts || v.Since != u.Since) {
			units = append(units, fmt.Sprintf("%s %s/%s restarts=%d %s -> %s/%s restarts=%d %s", u.Name, v.Active, v.Sub, v.Restarts, v.sinceText(), u.Active, u.Sub, u.Restarts, u.sinceText()))
		}
	}
	if old.ContainerStatus == "observed" && current.ContainerStatus == "observed" {
		oldContainers := map[string]hostInventoryContainer{}
		for _, c := range old.Containers {
			oldContainers[c.Name] = c
		}
		for _, c := range current.Containers {
			if v, ok := oldContainers[c.Name]; !ok {
				containers = append(containers, fmt.Sprintf("%s added: %s %s", c.Name, c.State, c.ImageID))
			} else if v != c {
				containers = append(containers, fmt.Sprintf("%s %s %s -> %s %s", c.Name, v.State, v.ImageID, c.State, c.ImageID))
			}
			delete(oldContainers, c.Name)
		}
		for name := range oldContainers {
			containers = append(containers, name+" removed")
		}
	}
	return platform, sortedUnique(units), sortedUnique(containers)
}

type hostInventoryKeys struct {
	processes, listeners, peers, files, streams []string
}

func hostInventoryKeySet(host hostInventory) hostInventoryKeys {
	var k hostInventoryKeys
	for _, p := range host.Processes {
		if !p.KernelThread {
			k.processes = append(k.processes, p.User+" "+p.program())
		}
	}
	for _, l := range host.Listeners {
		k.listeners = append(k.listeners, l.key())
	}
	for _, p := range host.Outbound {
		k.peers = append(k.peers, p.key())
	}
	for _, f := range host.Files {
		k.files = append(k.files, f.Path+" "+shortHash(f.SHA256))
	}
	if host.Mist != nil {
		for _, s := range host.Mist.Streams {
			k.streams = append(k.streams, s.describe())
		}
	}
	return k
}

// newKeys returns the distinct entries of current missing from previous.
func newKeys(previous, current []string) []string {
	seen := map[string]bool{}
	for _, key := range previous {
		seen[key] = true
	}
	var out []string
	for _, key := range sortedUnique(current) {
		if !seen[key] {
			out = append(out, key)
		}
	}
	return out
}

// diffHostInventory compares every readable host of current with the same
// host in previous. A host unreadable in either snapshot is skipped.
func diffHostInventory(previous, current hostInventoryReport) hostInventoryDiffReport {
	report := hostInventoryDiffReport{PreviousCollectedAt: previous.CollectedAt, Hosts: []hostInventoryHostDiff{}}
	before := map[string]hostInventory{}
	for _, host := range previous.Hosts {
		if host.Error == "" {
			before[host.Name] = host
		}
	}
	for _, host := range current.Hosts {
		if host.Error != "" {
			continue
		}
		old, ok := before[host.Name]
		if !ok {
			report.Hosts = append(report.Hosts, hostInventoryHostDiff{Host: host.Name, NotInPrevious: true})
			continue
		}
		was, now := hostInventoryKeySet(old), hostInventoryKeySet(host)
		platform, units, containers := inventoryWorkloadChanges(old, host)
		report.Hosts = append(report.Hosts, hostInventoryHostDiff{
			Host:             host.Name,
			NewProcesses:     newKeys(was.processes, now.processes),
			NewListeners:     newKeys(was.listeners, now.listeners),
			NewOutboundPeers: newKeys(was.peers, now.peers),
			NewFiles:         newKeys(was.files, now.files),
			NewMistStreams:   newKeys(was.streams, now.streams),
			PlatformChanges:  platform,
			UnitChanges:      units,
			ContainerChanges: containers,
		})
	}
	return report
}
