package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// refuseForeignService refuses the registration of a platform service on a
// machine that the operator's manifest does not run it on, or that did not
// come from that machine. An operator's login may register a listed service
// from anywhere. A machine without a service list accepts any service; that is
// counted. serviceID is the catalog entry the requested type belongs to, and
// both names have to be on the list. Other registrations, such as the edge
// capabilities Foghorn reports, are not a machine's own.
func (s *QuartermasterServer) refuseForeignService(ctx context.Context, queries *quartermasterdb.Queries, nodeID, serviceID, serviceType string) error {
	names := []string{serviceID, strings.ToLower(strings.TrimSpace(serviceType))}
	names = slices.DeleteFunc(names, func(name string) bool { return !servicedefs.IsPlatformService(name) })
	if len(names) == 0 {
		return nil
	}
	node, err := queries.GetNodeServicePolicy(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "node '%s' not found", nodeID)
	}
	if err != nil {
		return txStatusErrorf(err, codes.Internal, "database error: %v", err)
	}
	fields := logging.Fields{"node_id": nodeID, "service_type": names[0]}
	if len(node.PlatformServices) == 0 {
		if s.metrics != nil && s.metrics.MachineServiceUnknown != nil {
			s.metrics.MachineServiceUnknown.WithLabelValues(names[0]).Inc()
		}
		s.logger.WithFields(fields).WithField("caller_ip", extractClientIP(ctx)).
			Info("Registering a service on a machine without a service list")
		return nil
	}
	for _, name := range names {
		if !slices.Contains(node.PlatformServices, name) {
			s.recordMachineCallerRefusal(ctx, "bootstrap_service", "unlisted_service", fields)
			return status.Errorf(codes.FailedPrecondition, "the manifest does not run service %q on node %q", name, nodeID)
		}
	}
	if !callerMaySpeakFor(ctx, node.WireguardIp) {
		s.recordMachineCallerRefusal(ctx, "bootstrap_service", "wrong_address", fields)
		return status.Errorf(codes.FailedPrecondition, "service %q can register on node %q only from the node's recorded private network address", names[0], nodeID)
	}
	return nil
}
