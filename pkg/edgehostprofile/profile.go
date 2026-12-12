// Package edgehostprofile defines the host profile Foghorn delivers to edges
// and how a reported status compares with it. The profile is the host
// configuration an edge's host profile helper owns: settings the node_tuning
// role writes on platform hosts, which an enrolled edge receives through its
// control stream instead of a provisioning run.
package edgehostprofile

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Revision is the revision of Desired. Raise it whenever Desired changes; a
// helper applies a revision once and refuses any lower one.
const Revision uint32 = 1

// The automatic source-port range: the kernel default, the value node_tuning
// writes on every platform host.
const (
	LocalPortRangeLow  uint32 = 32768
	LocalPortRangeHigh uint32 = 60999
)

// maxReservedPorts bounds the list a helper accepts.
const maxReservedPorts = 64

// EdgeFixedListenerPorts are the ports an edge binds at fixed numbers on its
// host: Caddy, Helmsman, MistServer and the edge telemetry exporters. Every
// listener `cluster doctor` plans on an edge is among them.
func EdgeFixedListenerPorts() []uint32 {
	ports := []int{
		servicedefs.PublicHTTPPort,
		servicedefs.PublicHTTPSPort,
		servicedefs.CaddyAdminPort,
		servicedefs.Services["helmsman"].DefaultPort,
		servicedefs.HelmsmanManagementPort,
		servicedefs.Services["mistserver"].DefaultPort,
		servicedefs.MistAPIPort,
		servicedefs.MistRTMPPort,
		servicedefs.MistDTSCPort,
		servicedefs.MistRTSPPort,
		servicedefs.MistSRTPort,
		servicedefs.MistWebRTCPort,
		servicedefs.Services["vmagent"].DefaultPort,
		servicedefs.NodeExporterPort,
	}
	out := make([]uint32, 0, len(ports))
	for _, port := range ports {
		out = append(out, uint32(port)) //nolint:gosec // fixed port constants below 65536
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Desired returns the host profile every edge should run.
func Desired() *ipcpb.EdgeHostProfile {
	return &ipcpb.EdgeHostProfile{
		Revision:                   Revision,
		DisableMulticastResolution: true,
		LocalPortRangeLow:          LocalPortRangeLow,
		LocalPortRangeHigh:         LocalPortRangeHigh,
		ReservedPorts:              EdgeFixedListenerPorts(),
	}
}

// Validate checks a profile before anything acts on it. The helper runs as
// root and applies only what passes.
func Validate(p *ipcpb.EdgeHostProfile) error {
	if p == nil {
		return errors.New("no host profile")
	}
	if p.GetRevision() == 0 {
		return errors.New("host profile revision 0")
	}
	low, high := p.GetLocalPortRangeLow(), p.GetLocalPortRangeHigh()
	if low < 1024 || high > 65535 || low >= high {
		return fmt.Errorf("source-port range %d-%d: want 1024 <= low < high <= 65535", low, high)
	}
	ports := p.GetReservedPorts()
	if len(ports) > maxReservedPorts {
		return fmt.Errorf("%d reserved ports, at most %d", len(ports), maxReservedPorts)
	}
	for i, port := range ports {
		if port == 0 || port > 65535 {
			return fmt.Errorf("reserved port %d out of range", port)
		}
		if i > 0 && port <= ports[i-1] {
			return fmt.Errorf("reserved ports not ascending and unique at %d", port)
		}
	}
	return nil
}

// State is how a node's host profile compares with a desired revision.
type State string

const (
	StateApplied     State = "applied"
	StatePending     State = "pending"
	StateFailed      State = "failed"
	StateUnsupported State = "unsupported"
	StateNotReported State = "not_reported"
)

// Classify compares a node's reported status with the revision a Foghorn
// delivers. Only a reported applied revision at or past desired counts as
// applied: no report, or a report without that revision, is never success.
func Classify(desired uint32, status *ipcpb.EdgeHostProfileStatus) State {
	if status == nil {
		return StateNotReported
	}
	if desired > 0 && status.GetAppliedRevision() >= desired {
		return StateApplied
	}
	switch status.GetState() {
	case ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED:
		return StateUnsupported
	case ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED:
		if status.GetDesiredRevision() >= desired {
			return StateFailed
		}
	}
	return StatePending
}
