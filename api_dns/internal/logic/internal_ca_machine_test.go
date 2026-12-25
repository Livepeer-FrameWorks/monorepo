package logic

import (
	"context"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func newRefusalManager(qm internalCAQuartermaster) *InternalCAManager {
	manager := NewInternalCAManager(nil, qm, logging.NewLogger(), "example.test")
	manager.Metrics = InternalCAMetrics{
		Refusals:           prometheus.NewCounterVec(prometheus.CounterOpts{Name: "refusals"}, []string{"reason"}),
		ServiceListMissing: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "missing"}, []string{"service"}),
	}
	return manager
}

// mintsNewIssueToken holds the phrases after which a mesh agent replaces its
// issue token and asks once more.
var mintsNewIssueToken = []string{"issue token rejected:", "issue token kind ", "issue token purpose ", "issue token is not valid", "issue token is missing"}

func assertPermanentRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one naming %q", err, want)
	}
	for _, phrase := range mintsNewIssueToken {
		if strings.Contains(strings.ToLower(err.Error()), phrase) {
			t.Fatalf("error %q makes the agent replace a working token", err)
		}
	}
}

func TestAuthorizeIssueFollowsTheMachinesServiceList(t *testing.T) {
	for name, tc := range map[string]struct {
		services []string
		refused  bool
		missing  float64
	}{
		"listed":     {services: []string{"foghorn", "privateer"}},
		"not listed": {services: []string{"commodore", "privateer"}, refused: true},
		"no list":    {missing: 1},
	} {
		t.Run(name, func(t *testing.T) {
			manager := newRefusalManager(issueTokenQuartermaster{kind: "infrastructure_node", services: tc.services})
			_, err := manager.authorizeIssue(context.Background(), "node-a", "foghorn", "token")
			if tc.refused {
				assertPermanentRefusal(t, err, "does not run")
				if got := testutil.ToFloat64(manager.Metrics.Refusals.WithLabelValues("unlisted_service")); got != 1 {
					t.Fatalf("refusals = %v", got)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := testutil.ToFloat64(manager.Metrics.ServiceListMissing.WithLabelValues("foghorn")); got != tc.missing {
				t.Fatalf("machines without a list = %v, want %v", got, tc.missing)
			}
		})
	}
}
