package coordinator

import (
	"testing"
	"time"

	"frameworks/api_network_observer/internal/store"
	obs "github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
)

// gatewayFixture is an endpoint two reporting gateways check and no prober polls for.
func gatewayFixture(probers ...obs.Observer) (*store.State, Engine, time.Time, obs.Endpoint) {
	s, e, now, p := fixture()
	delete(s.Observers, "eu")
	for _, id := range []string{"gateway:a", "gateway:b"} {
		s.Observers[id] = obs.Observer{ID: id, Kind: "gateway", LastSeen: now}
	}
	for _, prober := range probers {
		s.Observers[prober.ID] = prober
	}
	return s, e, now, p
}

func TestGatewayChecksDecideAvailabilityWithoutProbers(t *testing.T) {
	check := func(id string, age time.Duration, success, qualifying bool) obs.Check {
		return obs.Check{ObserverID: id, ObservedAt: time.Now().UTC().Add(-age), Success: success, Qualifying: qualifying}
	}
	for name, tc := range map[string]struct {
		checks []obs.Check
		want   string
	}{
		"success from the last full poll":            {[]obs.Check{check("gateway:a", 25*time.Minute, true, true)}, "up"},
		"success after one missed poll":              {[]obs.Check{check("gateway:a", 50*time.Minute, true, true)}, "up"},
		"success past the window":                    {[]obs.Check{check("gateway:a", 61*time.Minute, true, true)}, "unknown"},
		"one gateway reaches it, the other does not": {[]obs.Check{check("gateway:a", time.Minute, false, true), check("gateway:b", 25*time.Minute, true, true)}, "up"},
		"every reporting gateway fails":              {[]obs.Check{check("gateway:a", time.Minute, false, true), check("gateway:b", 25*time.Minute, false, true)}, "unavailable"},
		"the failure is not the endpoint's":          {[]obs.Check{check("gateway:a", time.Minute, false, false), check("gateway:b", time.Minute, false, true)}, "unknown"},
		"only a gateway that stopped reporting":      {[]obs.Check{check("gateway:gone", time.Minute, true, true)}, "unknown"},
		"never checked":                              {nil, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			s, e, now, p := gatewayFixture()
			p.Checks = tc.checks
			// The probers' last assignment outlives them until the next check is due.
			p.AssignedObservers = []string{"eu"}
			p.NextCheck = now.Add(time.Minute)
			s.Endpoints[p.ID] = p
			e.Schedule(s, now)
			if got := s.Endpoints[p.ID].Status; got != tc.want {
				t.Fatalf("status %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReportingProberKeepsItsOwnAvailabilityWindow(t *testing.T) {
	now := time.Now().UTC()
	s, e, now, p := gatewayFixture(obs.Observer{ID: "eu", Kind: "prober", LastSeen: now})
	p.Checks = []obs.Check{{ObserverID: "gateway:a", ObservedAt: now.Add(-25 * time.Minute), Success: true, Qualifying: true}}
	s.Endpoints[p.ID] = p
	e.Schedule(s, now)
	if got := s.Endpoints[p.ID].Status; got != "unknown" {
		t.Fatalf("status %q, want unknown while a prober measures at its cadence", got)
	}
}
