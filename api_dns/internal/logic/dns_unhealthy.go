package logic

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// A cluster service that keeps its published DNS without any healthy node is
// logged at warn when the state begins, then again after
// noHealthyNodesReminderInterval, with each later reminder twice as far
// from the previous one up to noHealthyNodesMaxReminderInterval. A self-hosted
// cluster whose only edge stays offline for weeks therefore warns about once a
// day. Reconcile ticks in between log at debug and are counted into the next
// reminder; the gauge carries the state continuously.
const (
	noHealthyNodesReminderInterval    = time.Hour
	noHealthyNodesMaxReminderInterval = 24 * time.Hour
)

// dnsWithoutHealthyNodesSince holds, per cluster service whose registered
// nodes are all unhealthy, the Unix time that state began. A labelset exists
// only while the state lasts.
var dnsWithoutHealthyNodesSince = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "navigator_dns_without_healthy_nodes_since_timestamp_seconds",
	Help: "Unix time since which a cluster service has registered nodes but none healthy, so Navigator keeps its published DNS",
}, []string{"cluster", "service_type"})

type noHealthyNodesState struct {
	cluster          string
	serviceType      string
	since            time.Time
	lastWarned       time.Time
	reminderInterval time.Duration
	// reconciles counts every reconcile that observed the state.
	reconciles int64
	// suppressed counts the reconciles logged at debug since the last warn.
	suppressed int64
}

// noHealthyNodesObservation is what one reconcile in the no-healthy-node state
// reports to the caller.
type noHealthyNodesObservation struct {
	since      time.Time
	reconciles int64
	// warn is set for the reconcile that opens the state and for each
	// reminder; suppressed is then the number of debug-only reconciles since
	// the previous warning.
	warn       bool
	suppressed int64
}

func noHealthyNodesKey(cluster, serviceType string) string {
	return cluster + "|" + serviceType
}

// markNoHealthyNodes records that the cluster service has registered nodes and
// none healthy.
func (m *DNSManager) markNoHealthyNodes(cluster, serviceType string, now time.Time) noHealthyNodesObservation {
	m.noHealthyMu.Lock()
	defer m.noHealthyMu.Unlock()
	if m.noHealthy == nil {
		m.noHealthy = map[string]*noHealthyNodesState{}
	}
	key := noHealthyNodesKey(cluster, serviceType)
	state, ok := m.noHealthy[key]
	if !ok {
		state = &noHealthyNodesState{
			cluster:          cluster,
			serviceType:      serviceType,
			since:            now,
			lastWarned:       now,
			reminderInterval: noHealthyNodesReminderInterval,
			reconciles:       1,
		}
		m.noHealthy[key] = state
		dnsWithoutHealthyNodesSince.WithLabelValues(cluster, serviceType).Set(float64(now.Unix()))
		return noHealthyNodesObservation{since: now, reconciles: 1, warn: true}
	}
	state.reconciles++
	if now.Sub(state.lastWarned) < state.reminderInterval {
		state.suppressed++
		return noHealthyNodesObservation{since: state.since, reconciles: state.reconciles}
	}
	observation := noHealthyNodesObservation{
		since:      state.since,
		reconciles: state.reconciles,
		warn:       true,
		suppressed: state.suppressed,
	}
	state.lastWarned = now
	state.suppressed = 0
	state.reminderInterval = min(2*state.reminderInterval, noHealthyNodesMaxReminderInterval)
	return observation
}

// clearNoHealthyNodes ends the no-healthy-node state of a cluster service and
// returns when it began and how many reconciles observed it, if it was set.
func (m *DNSManager) clearNoHealthyNodes(cluster, serviceType string) (since time.Time, reconciles int64, wasSet bool) {
	m.noHealthyMu.Lock()
	defer m.noHealthyMu.Unlock()
	key := noHealthyNodesKey(cluster, serviceType)
	state, ok := m.noHealthy[key]
	if !ok {
		return time.Time{}, 0, false
	}
	delete(m.noHealthy, key)
	dnsWithoutHealthyNodesSince.DeleteLabelValues(cluster, serviceType)
	return state.since, state.reconciles, true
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
