package logic

import (
	"context"
	"fmt"
	"net"
	"slices"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/peer"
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
func (m *InternalCAManager) refuse(ctx context.Context, reason, nodeID, serviceType string, err error) error {
	if m.Metrics.Refusals != nil {
		m.Metrics.Refusals.WithLabelValues(reason).Inc()
	}
	if m.logger != nil {
		m.logger.WithFields(logging.Fields{
			"reason": reason, "node_id": nodeID, "service_type": serviceType, "caller_ip": callerIP(ctx),
		}).Warn("Refused an internal certificate because of the machine it is for")
	}
	return err
}

func callerIP(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(p.Addr.String()); err == nil {
		return host
	}
	return p.Addr.String()
}

// refuseOtherMachine refuses a request that does not come from the node's
// recorded private address. It applies to every request, whatever its token
// and also when a stored certificate answers it. Loopback is no machine's
// address: the agent on Navigator's own host connects to its private address.
func (m *InternalCAManager) refuseOtherMachine(ctx context.Context, node *quartermasterpb.InfrastructureNode, nodeID, serviceType string) error {
	if grpcutil.CalledFromMachine(ctx, node.GetWireguardIp()) {
		return nil
	}
	return m.refuse(ctx, "wrong_address", nodeID, serviceType, fmt.Errorf("node %q can get certificates only from its recorded private network address", nodeID))
}

// refuseUnlistedService refuses a certificate for a platform service that the
// operator's manifest does not run on the node. A node without a service list
// gets a certificate for any service registered on it; that is counted. Names
// that are not platform services are not on any list.
func (m *InternalCAManager) refuseUnlistedService(ctx context.Context, node *quartermasterpb.InfrastructureNode, nodeID, serviceType string) error {
	if !servicedefs.IsPlatformService(serviceType) || slices.Contains(node.GetPlatformServices(), serviceType) {
		return nil
	}
	if len(node.GetPlatformServices()) > 0 {
		return m.refuse(ctx, "unlisted_service", nodeID, serviceType, fmt.Errorf("the manifest does not run service %q on node %q", serviceType, nodeID))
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
