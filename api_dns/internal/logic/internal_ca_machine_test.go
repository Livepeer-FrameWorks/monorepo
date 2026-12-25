package logic

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// fromMachine is the context of a call whose connection comes from ip.
func fromMachine(ip string) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40112}})
}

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
			manager := newRefusalManager(issueTokenQuartermaster{kind: "infrastructure_node", services: tc.services, address: testMachineAddress})
			_, err := manager.authorizeIssue(fromMachine(testMachineAddress), "node-a", "foghorn", "token")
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

// The token does not say where a request comes from, so a valid one is not
// enough: the request must come from the machine it is for.
func TestAuthorizeIssueAnswersOnlyTheMachineItself(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx      context.Context
		recorded string
		allowed  bool
	}{
		"the machine":                   {ctx: fromMachine("10.88.0.7"), recorded: "10.88.0.7", allowed: true},
		"the machine on an IPv6 socket": {ctx: fromMachine("::ffff:10.88.0.7"), recorded: "10.88.0.7", allowed: true},
		"another machine":               {ctx: fromMachine("10.88.0.8"), recorded: "10.88.0.7"},
		"loopback":                      {ctx: fromMachine("127.0.0.1"), recorded: "10.88.0.7"},
		"another machine that names the machine in its metadata": {
			ctx:      metadata.NewIncomingContext(fromMachine("10.88.0.8"), metadata.Pairs("x-forwarded-for", "10.88.0.7")),
			recorded: "10.88.0.7",
		},
		"no connection address":                {ctx: context.Background(), recorded: "10.88.0.7"},
		"a machine without a recorded address": {ctx: fromMachine("10.88.0.7")},
	} {
		t.Run(name, func(t *testing.T) {
			manager := newRefusalManager(issueTokenQuartermaster{kind: "infrastructure_node", address: tc.recorded})
			_, err := manager.authorizeIssue(tc.ctx, "node-a", "foghorn", "token")
			if tc.allowed {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			assertPermanentRefusal(t, err, "only from its recorded private network address")
			if got := testutil.ToFloat64(manager.Metrics.Refusals.WithLabelValues("wrong_address")); got != 1 {
				t.Fatalf("refusals = %v", got)
			}
		})
	}
}

// A stored certificate is given out under the same rule as a new one.
func TestIssueInternalCertGivesAStoredCertificateOnlyToItsMachine(t *testing.T) {
	manager, _, _ := newIdentityCAManager(t)
	if _, err := manager.IssueInternalCert(fromMachine(testMachineAddress), "regional-eu-1", "foghorn", "token"); err != nil {
		t.Fatal(err)
	}
	cert, err := manager.IssueInternalCert(fromMachine("10.88.0.8"), "regional-eu-1", "foghorn", "token")
	if cert != nil {
		t.Fatal("another machine got the stored certificate")
	}
	assertPermanentRefusal(t, err, "only from its recorded private network address")
}
