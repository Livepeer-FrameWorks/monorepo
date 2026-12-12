package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// policyTestMonitor serves one gateway whose TicketBroker reads depositMilli
// and reserveMilli thousandths of an ETH, against a 0.1 ETH top-up policy.
func policyTestMonitor(t *testing.T, gateway string, depositMilli, reserveMilli int64) (*LivepeerDepositMonitor, *logtest.Hook) {
	t.Helper()
	milliETH := new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil)
	word := func(v *big.Int) string { return fmt.Sprintf("%064x", v) }
	senderInfo := "0x" + word(new(big.Int).Mul(milliETH, big.NewInt(depositMilli))) + word(big.NewInt(0)) +
		word(new(big.Int).Mul(milliETH, big.NewInt(reserveMilli))) + word(big.NewInt(0))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if decodeErr := json.NewDecoder(r.Body).Decode(&req); decodeErr != nil {
			t.Errorf("decode RPC request: %v", decodeErr)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_getBalance":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x0"}`))
		case "eth_call":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%q}`, senderInfo)
		default:
			t.Errorf("unexpected RPC method %q", req.Method)
		}
	}))
	t.Cleanup(server.Close)

	logger := logging.NewLogger()
	logger.SetLevel(logrus.DebugLevel)
	hook := logtest.NewLocal(logger)
	gauge := func(name string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, []string{"gateway"})
	}
	monitor := &LivepeerDepositMonitor{
		logger: logger, rpcEndpoint: server.URL,
		depositLowThreshold: 0.1, reserveLowThreshold: 0.1,
		qm: &fakeLivepeerServiceDiscoveryClient{resp: &quartermasterpb.ServiceDiscoveryResponse{Instances: []*quartermasterpb.ServiceInstance{{
			Status: "running", Host: stringPtr("10.0.0.1"), Port: int32Ptr(8935),
			Metadata: map[string]string{"wallet_address": gateway},
		}}}},
		gateways:     map[string]*GatewayDepositState{},
		depositGauge: gauge("test_deposit"), reserveGauge: gauge("test_reserve"), ethGauge: gauge("test_eth"),
		depositLowGauge: gauge("test_deposit_low"), reserveLowGauge: gauge("test_reserve_low"),
	}
	return monitor, hook
}

func warnings(hook *logtest.Hook) []*logrus.Entry {
	var out []*logrus.Entry
	for _, e := range hook.AllEntries() {
		if e.Level <= logrus.WarnLevel {
			out = append(out, e)
		}
	}
	return out
}

// A reserve below the top-up policy is reported as the reserve, with both
// balances, and never as a low deposit: the two drain for different reasons
// and an operator reading the log must know which one Purser will refill.
func TestCheckAllReportsReserveBelowPolicySeparatelyFromDeposit(t *testing.T) {
	gateway := "0x" + strings.Repeat("ab", 20)
	monitor, hook := policyTestMonitor(t, gateway, 150, 50)
	monitor.checkAll(context.Background())

	got := warnings(hook)
	if len(got) != 1 {
		t.Fatalf("got %d warnings, want exactly one for the reserve: %v", len(got), messages(got))
	}
	entry := got[0]
	if strings.Contains(strings.ToLower(entry.Message), "deposit") {
		t.Fatalf("reserve below policy logged as %q, which names the deposit", entry.Message)
	}
	if !strings.Contains(entry.Message, "reserve") || !strings.Contains(entry.Message, "top-up policy") {
		t.Fatalf("message %q does not say the reserve is below the top-up policy threshold", entry.Message)
	}
	for _, field := range []string{"deposit_eth", "reserve_eth", "topup_threshold_eth"} {
		if _, ok := entry.Data[field]; !ok {
			t.Fatalf("reserve warning lacks %s: %v", field, entry.Data)
		}
	}
	if v, _ := entry.Data["reserve_eth"].(float64); v < 0.049 || v > 0.051 {
		t.Fatalf("reserve_eth = %v, want 0.05", entry.Data["reserve_eth"])
	}
}

// A deposit and a reserve both below policy produce one warning each.
func TestCheckAllReportsDepositAndReserveBelowPolicyEach(t *testing.T) {
	gateway := "0x" + strings.Repeat("cd", 20)
	monitor, hook := policyTestMonitor(t, gateway, 50, 50)
	monitor.checkAll(context.Background())

	got := warnings(hook)
	if len(got) != 2 {
		t.Fatalf("got %d warnings, want one for the deposit and one for the reserve: %v", len(got), messages(got))
	}
	var deposit, reserve bool
	for _, e := range got {
		switch {
		case strings.Contains(e.Message, "deposit") && !strings.Contains(e.Message, "reserve"):
			deposit = true
		case strings.Contains(e.Message, "reserve") && !strings.Contains(e.Message, "deposit"):
			reserve = true
		}
	}
	if !deposit || !reserve {
		t.Fatalf("warnings %v do not separate the deposit from the reserve", messages(got))
	}
}

// With an earlier reading in the drain window the warning carries the
// estimated runway at the observed drain rate; without one it carries none.
func TestCheckAllLogsDepositRunwayFromRecentDrain(t *testing.T) {
	gateway := "0x" + strings.Repeat("ef", 20)
	monitor, hook := policyTestMonitor(t, gateway, 50, 150)
	monitor.checkAll(context.Background())
	first := warnings(hook)
	if len(first) != 1 {
		t.Fatalf("got %d warnings, want one: %v", len(first), messages(first))
	}
	if _, ok := first[0].Data["deposit_runway"]; ok {
		t.Fatalf("first reading has no drain history but logged a runway: %v", first[0].Data)
	}

	// The deposit read 0.15 ETH an hour ago: 0.1 ETH/h leaves 30 minutes.
	monitor.history[gateway] = append([]balanceSample{{at: time.Now().Add(-time.Hour), deposit: 0.15, reserve: 0.15}}, monitor.history[gateway]...)
	hook.Reset()
	monitor.checkAll(context.Background())
	second := warnings(hook)
	if len(second) != 1 {
		t.Fatalf("got %d warnings, want one: %v", len(second), messages(second))
	}
	runway, ok := second[0].Data["deposit_runway"].(string)
	if !ok {
		t.Fatalf("deposit warning lacks deposit_runway: %v", second[0].Data)
	}
	d, err := time.ParseDuration(runway)
	if err != nil || d < 29*time.Minute || d > 31*time.Minute {
		t.Fatalf("deposit_runway = %q, want about 30m", runway)
	}
}

func TestDrainRunwayIgnoresTopUpsAndShortWindows(t *testing.T) {
	now := time.Now()
	deposit := func(s balanceSample) float64 { return s.deposit }
	cases := []struct {
		name    string
		samples []balanceSample
		want    time.Duration
		ok      bool
	}{
		{"single sample", []balanceSample{{at: now, deposit: 1}}, 0, false},
		{"window too short", []balanceSample{{at: now.Add(-5 * time.Minute), deposit: 2}, {at: now, deposit: 1}}, 0, false},
		{"no drain", []balanceSample{{at: now.Add(-time.Hour), deposit: 1}, {at: now, deposit: 1}}, 0, false},
		// 0.1 drained, top-up of 0.5, 0.1 drained over 2h: 0.1 ETH/h, 0.4 left.
		{"top-up ignored", []balanceSample{
			{at: now.Add(-2 * time.Hour), deposit: 0.1},
			{at: now.Add(-time.Hour), deposit: 0.0},
			{at: now.Add(-50 * time.Minute), deposit: 0.5},
			{at: now, deposit: 0.4},
		}, 4 * time.Hour, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := drainRunway(tc.samples, deposit)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && (got < tc.want-time.Minute || got > tc.want+time.Minute) {
				t.Fatalf("runway = %v, want %v", got, tc.want)
			}
		})
	}
}

func messages(entries []*logrus.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Message)
	}
	return out
}
