package control

import (
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"
)

// suspendedNodes maps the node IDs of operator-suspended tenants to their
// suspendedNode. The background suspension check writes it, so a request that
// asks NodeSuspended waits on no database or service.
var suspendedNodes sync.Map

type suspendedNode struct {
	tenantID string
	seenAt   time.Time
}

// NodeSuspended reports whether the last suspension check found nodeID's
// tenant suspended by an operator. An unknown node is not suspended: a node
// whose control stream dropped keeps serving its media.
func NodeSuspended(nodeID string) bool {
	_, suspended := suspendedNodes.Load(nodeID)
	return suspended
}

// recordSuspendedTenant remembers the tenant's nodes. The shared node state
// names nodes connected to other replicas, and the entry outlives the node's
// removal from it.
func recordSuspendedTenant(tenantID string) {
	node := suspendedNode{tenantID: tenantID, seenAt: time.Now()}
	for _, nodeID := range state.DefaultManager().NodeIDsOfTenant(tenantID) {
		suspendedNodes.Store(nodeID, node)
	}
	for nodeID, c := range registeredConns() {
		if c.ownerTenantID == tenantID {
			suspendedNodes.Store(nodeID, node)
		}
	}
}

func forgetSuspendedTenant(tenantID string) {
	suspendedNodes.Range(func(nodeID, value any) bool {
		if node, ok := value.(suspendedNode); ok && node.tenantID == tenantID {
			suspendedNodes.CompareAndDelete(nodeID, value)
		}
		return true
	})
}

// suspendedNodeTenants returns the tenants of remembered nodes and drops a node
// once every balancer capability it could hold has expired.
func suspendedNodeTenants(now time.Time) []string {
	var tenants []string
	suspendedNodes.Range(func(nodeID, value any) bool {
		node, ok := value.(suspendedNode)
		if !ok || now.Sub(node.seenAt) > balancerCapabilityTTL+time.Minute {
			suspendedNodes.CompareAndDelete(nodeID, value)
			return true
		}
		tenants = append(tenants, node.tenantID)
		return true
	})
	return tenants
}
