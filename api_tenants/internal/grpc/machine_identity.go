package grpc

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"

	"google.golang.org/grpc/codes"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// The service token is the same on every machine, so it does not say which
// machine calls. The private network does: a packet from a machine's private
// address was encrypted with that machine's key.

var errNotFromMachine = errors.New("call did not come from the machine's private network address")

// callerMaySpeakFor reports whether the caller may act as the machine at the
// recorded private address: it calls from that address, or it is a platform
// operator's login.
func callerMaySpeakFor(ctx context.Context, recordedIP string) bool {
	return ctxkeys.IsPlatformOperator(ctx) || grpcutil.CalledFromMachine(ctx, recordedIP)
}

// recordMachineCallerRefusal counts and logs a request refused because of the
// machine it came from.
func (s *QuartermasterServer) recordMachineCallerRefusal(ctx context.Context, operation, reason string, fields logging.Fields) {
	if s.metrics != nil && s.metrics.MachineCallerRefusals != nil {
		s.metrics.MachineCallerRefusals.WithLabelValues(operation, reason).Inc()
	}
	s.logger.WithFields(fields).WithFields(logging.Fields{
		"operation": operation, "reason": reason, "caller_ip": extractClientIP(ctx),
	}).Warn("Refused a request because of the machine it came from")
}

// refuseForeignNodeIdentity refuses a registration that would change what the
// registry holds a machine to be, or claim a private address, unless it comes
// from that machine. A machine without a recorded address may claim the one it
// calls from. A registration that changes nothing is accepted from anywhere,
// because the mesh agent repeats it at every start.
func (s *QuartermasterServer) refuseForeignNodeIdentity(ctx context.Context, node quartermasterdb.NodeMachineIdentityRow, recorded bool, req *quartermasterpb.CreateNodeRequest) error {
	fields := logging.Fields{"node_id": req.GetNodeId(), "cluster_id": req.GetClusterId()}
	if !recorded {
		if req.GetWireguardIp() == "" || callerMaySpeakFor(ctx, req.GetWireguardIp()) {
			return nil
		}
		s.recordMachineCallerRefusal(ctx, "create_node", "claimed_address", fields)
		return txStatusErrorf(errNotFromMachine, codes.FailedPrecondition,
			"node %s can claim a private address only by calling from it", req.GetNodeId())
	}
	// The write skips these nodes, and its refusal names the actual reason.
	if nodeStatusIsTerminal(node.Status) || node.ClusterID != req.GetClusterId() {
		return nil
	}
	changed := changedNodeIdentity(node, req)
	if len(changed) == 0 {
		return nil
	}
	address, reason := node.WireguardIP.String, "wrong_address"
	if address == "" {
		address, reason = req.GetWireguardIp(), "claimed_address"
	}
	if callerMaySpeakFor(ctx, address) {
		return nil
	}
	fields["changed"] = changed
	s.recordMachineCallerRefusal(ctx, "create_node", reason, fields)
	return txStatusErrorf(errNotFromMachine, codes.FailedPrecondition,
		"node %s can change its %s only from its recorded private network address or with a platform operator's login",
		req.GetNodeId(), strings.Join(changed, ", "))
}

// changedNodeIdentity names the parts of a machine's recorded identity the
// registration would change. The name is one of them because the private
// network resolves it, and the internal address because peers dial it when no
// external address is recorded. A field the request leaves out stays as it is.
func changedNodeIdentity(node quartermasterdb.NodeMachineIdentityRow, req *quartermasterpb.CreateNodeRequest) []string {
	var changed []string
	add := func(isChanged bool, name string) {
		if isChanged {
			changed = append(changed, name)
		}
	}
	add(addressChanges(node.WireguardIP, req.WireguardIp), "private address")
	add(req.WireguardPublicKey != nil && node.WireguardPublicKey.String != req.GetWireguardPublicKey(), "public key")
	add(req.GetWireguardPort() > 0 && node.WireguardListenPort.Int32 != req.GetWireguardPort(), "port")
	add(addressChanges(node.ExternalIP, req.ExternalIp), "external address")
	add(addressChanges(node.InternalIP, req.InternalIp), "internal address")
	add(node.NodeName != req.GetNodeName(), "name")
	add(node.NodeType != req.GetNodeType(), "type")
	return changed
}

func addressChanges(recorded sql.NullString, requested *string) bool {
	if requested == nil {
		return false
	}
	have, haveErr := netip.ParseAddr(recorded.String)
	want, wantErr := netip.ParseAddr(strings.TrimSuffix(strings.TrimSpace(*requested), "/32"))
	return haveErr != nil || wantErr != nil || have.Unmap() != want.Unmap()
}
