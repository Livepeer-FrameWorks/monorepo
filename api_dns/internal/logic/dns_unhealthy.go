package logic

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// noHealthyNodesReminderInterval bounds how often a cluster service that keeps
// its published DNS without any healthy node is logged at warn again. The
// state change is logged when it happens; reconcile ticks in between log at
// debug, and the gauge carries the state continuously.
const noHealthyNodesReminderInterval = time.Hour

// dnsWithoutHealthyNodesSince holds, per cluster service whose registered
// nodes are all unhealthy, the Unix time that state began. A labelset exists
// only while the state lasts.
var dnsWithoutHealthyNodesSince = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "navigator_dns_without_healthy_nodes_since_timestamp_seconds",
	Help: "Unix time since which a cluster service has registered nodes but none healthy, so Navigator keeps its published DNS",
}, []string{"cluster", "service_type"})

type noHealthyNodesState struct {
	cluster     string
	serviceType string
	since       time.Time
	lastWarned  time.Time
}

func noHealthyNodesKey(cluster, serviceType string) string {
	return cluster + "|" + serviceType
}

// markNoHealthyNodes records that the cluster service has registered nodes and
// none healthy. It returns when the state began and whether this observation
// is due a warn: the first one, or the first after the reminder interval.
func (m *DNSManager) markNoHealthyNodes(cluster, serviceType string, now time.Time) (since time.Time, warn bool) {
	m.noHealthyMu.Lock()
	defer m.noHealthyMu.Unlock()
	if m.noHealthy == nil {
		m.noHealthy = map[string]*noHealthyNodesState{}
	}
	key := noHealthyNodesKey(cluster, serviceType)
	state, ok := m.noHealthy[key]
	if !ok {
		state = &noHealthyNodesState{cluster: cluster, serviceType: serviceType, since: now, lastWarned: now}
		m.noHealthy[key] = state
		dnsWithoutHealthyNodesSince.WithLabelValues(cluster, serviceType).Set(float64(now.Unix()))
		return now, true
	}
	if now.Sub(state.lastWarned) >= noHealthyNodesReminderInterval {
		state.lastWarned = now
		return state.since, true
	}
	return state.since, false
}

// clearNoHealthyNodes ends the no-healthy-node state of a cluster service and
// returns when it began, if it was set.
func (m *DNSManager) clearNoHealthyNodes(cluster, serviceType string) (since time.Time, wasSet bool) {
	m.noHealthyMu.Lock()
	defer m.noHealthyMu.Unlock()
	key := noHealthyNodesKey(cluster, serviceType)
	state, ok := m.noHealthy[key]
	if !ok {
		return time.Time{}, false
	}
	delete(m.noHealthy, key)
	dnsWithoutHealthyNodesSince.DeleteLabelValues(cluster, serviceType)
	return state.since, true
}

// forgetNoHealthyNodesOutside ends the state for every cluster of serviceType
// that a full sync no longer lists.
func (m *DNSManager) forgetNoHealthyNodesOutside(serviceType string, listed map[string]struct{}) {
	m.noHealthyMu.Lock()
	defer m.noHealthyMu.Unlock()
	for key, state := range m.noHealthy {
		if state.serviceType != serviceType {
			continue
		}
		if _, keep := listed[state.cluster]; keep {
			continue
		}
		delete(m.noHealthy, key)
		dnsWithoutHealthyNodesSince.DeleteLabelValues(state.cluster, serviceType)
	}
}
