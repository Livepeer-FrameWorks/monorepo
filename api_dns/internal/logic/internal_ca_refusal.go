package logic

import (
	"fmt"
	"slices"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"

	"github.com/prometheus/client_golang/prometheus"
)

// InternalCAMetrics counts the decisions about internal certificates that
// depend on the machine. A nil field is not counted.
type InternalCAMetrics struct {
	// Refusals counts refused certificate requests by reason.
	Refusals *prometheus.CounterVec
	// ServiceListMissing counts requests answered for a machine without a
	// service list, by service.
	ServiceListMissing *prometheus.CounterVec
}

// refuse counts and logs a certificate request that this machine may not make,
// and returns the error for it. The text must not contain a phrase after which
// the mesh agent replaces its issue token (isRefreshableIssueTokenRejection in
// api_mesh), because a new token does not change the answer.
func (m *InternalCAManager) refuse(reason, nodeID, serviceType string, err error) error {
	if m.Metrics.Refusals != nil {
		m.Metrics.Refusals.WithLabelValues(reason).Inc()
	}
	if m.logger != nil {
		m.logger.WithFields(logging.Fields{
			"reason": reason, "node_id": nodeID, "service_type": serviceType,
		}).Warn("Refused an internal certificate because of the machine it is for")
	}
	return err
}

// refuseUnlistedService refuses a certificate for a platform service that the
// operator's manifest does not run on the node. A node without a service list
// gets a certificate for any service registered on it; that is counted. Names
// that are not platform services are not on any list.
func (m *InternalCAManager) refuseUnlistedService(node *quartermasterpb.InfrastructureNode, nodeID, serviceType string) error {
	if !servicedefs.IsPlatformService(serviceType) || slices.Contains(node.GetPlatformServices(), serviceType) {
		return nil
	}
	if len(node.GetPlatformServices()) > 0 {
		return m.refuse("unlisted_service", nodeID, serviceType, fmt.Errorf("the manifest does not run service %q on node %q", serviceType, nodeID))
	}
	if m.Metrics.ServiceListMissing != nil {
		m.Metrics.ServiceListMissing.WithLabelValues(serviceType).Inc()
	}
	// Agents ask again for every service on each sync, so the log names each once.
	if _, logged := m.missingListLogged.LoadOrStore(nodeID+"/"+serviceType, true); !logged && m.logger != nil {
		m.logger.WithFields(logging.Fields{"node_id": nodeID, "service_type": serviceType}).
			Info("Answering a certificate request for a machine without a service list")
	}
	return nil
}
