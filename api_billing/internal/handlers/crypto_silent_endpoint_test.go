package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// silentEndpoint accepts JSON-RPC requests and never answers them.
func silentEndpoint(t *testing.T) string {
	t.Helper()
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		select {
		case <-request.Context().Done():
		case <-stop:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })
	return server.URL
}

// Two of three endpoints agree; the third never answers. The agreed answer is
// returned without waiting for it.
func TestQuorumReadsDoNotWaitForASilentEndpoint(t *testing.T) {
	a, b := newFakeChain(120), newFakeChain(120)
	network := configureQuorumEndpoints(t, silentEndpoint(t), a.serve(t), b.serve(t))
	monitor := &CryptoMonitor{rpc: NewRPCClient()}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	if err := monitor.verifyRPCChainID(ctx, network); err != nil {
		t.Errorf("chain check: %v", err)
	}
	if latest, err := monitor.rpcBlockNumber(ctx, network); err != nil || latest != 130 {
		t.Errorf("latest head = %d, %v; want 130", latest, err)
	}
	if head, err := monitor.quorumFinalityHead(ctx, network); err != nil || head.Number != 120 {
		t.Errorf("finalized head = %+v, %v; want 120", head, err)
	}
	if block, err := monitor.rpcBlockByNumber(ctx, network, 110, false); err != nil || block.Hash != a.blockHash(110) {
		t.Errorf("block 110 = %+v, %v", block, err)
	}
}

// interceptEndpoint forwards requests to the endpoint at url. before sees each
// request body first and may take time; a request it returns false for is never
// answered.
func interceptEndpoint(t *testing.T, url string, before func(body string) bool) string {
	t.Helper()
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if !before(string(body)) {
			select {
			case <-request.Context().Done():
			case <-stop:
			}
			return
		}
		forward, err := http.NewRequestWithContext(request.Context(), http.MethodPost, url, strings.NewReader(string(body)))
		if err != nil {
			return
		}
		response, err := http.DefaultTransport.RoundTrip(forward)
		if err != nil {
			return
		}
		defer response.Body.Close()
		_, _ = io.Copy(writer, response.Body)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })
	return server.URL
}

func TestRPCClientEndsCallsByItself(t *testing.T) {
	client := &RPCClient{silenceLimit: 200 * time.Millisecond, callLimit: time.Second}
	var result string
	started := time.Now()
	for name, call := range map[string]func(string) error{
		"single": func(url string) error { return client.CallEndpoint(t.Context(), url, "eth_chainId", []any{}, &result) },
		"batch": func(url string) error {
			return client.BatchCallEndpoint(t.Context(), url, []RPCBatchCall{{Method: "eth_chainId", Result: &result}})
		},
	} {
		if err := call(silentEndpoint(t)); !errors.Is(err, context.DeadlineExceeded) || cryptoScannerErrorReason(err) != "timeout" {
			t.Errorf("%s call to a silent endpoint = %v, want a timeout", name, err)
		}
	}
	if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
		t.Errorf("two silent calls took %s", elapsed)
	}

	// An answer that keeps arriving is not cut off by the silence limit, only by the call limit.
	drip := func(parts int) string {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			for range parts {
				_, _ = io.WriteString(writer, " ")
				_ = http.NewResponseController(writer).Flush()
				time.Sleep(100 * time.Millisecond)
			}
			_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":1,"result":"0x2a"}`)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	if err := client.CallEndpoint(t.Context(), drip(5), "eth_chainId", []any{}, &result); err != nil || result != "0x2a" {
		t.Errorf("slow answer = %q, %v; want it complete", result, err)
	}
	if err := client.CallEndpoint(t.Context(), drip(30), "eth_chainId", []any{}, &result); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("endless answer = %v, want a timeout", err)
	}
}

// One answer of three is no quorum, however long the others stay silent.
func TestSilentEndpointsDoNotLowerTheQuorum(t *testing.T) {
	reporting := newFakeChain(120)
	network := configureQuorumEndpoints(t, silentEndpoint(t), reporting.serve(t), silentEndpoint(t))
	reporting.logs = append(reporting.logs, fakeUSDCTransferLog(network, quorumTestAddress, 5_000_000, 105, reporting))
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	monitor := &CryptoMonitor{db: db, rpc: &RPCClient{silenceLimit: 200 * time.Millisecond}}
	_, err = monitor.scanBatch(t.Context(), network, 100, 110, map[string]struct{}{quorumTestAddress: {}})
	if err == nil || cryptoScannerErrorReason(err) != "quorum" {
		t.Fatalf("scanBatch with one of three endpoints answering = %v, want a quorum failure", err)
	}
	if _, err = monitor.quorumFinalityHead(t.Context(), network); err == nil || cryptoScannerErrorReason(err) != "quorum" {
		t.Fatalf("finalized head with one of three endpoints answering = %v, want a quorum failure", err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An endpoint that lags behind but answers first does not hold the head back.
func TestFinalityHeadWaitsForASlowerHigherAnswer(t *testing.T) {
	lagging, fast, slow := newFakeChain(90), newFakeChain(120), newFakeChain(120)
	slowURL := interceptEndpoint(t, slow.serve(t), func(string) bool { time.Sleep(200 * time.Millisecond); return true })
	network := configureQuorumEndpoints(t, lagging.serve(t), fast.serve(t), slowURL)
	monitor := &CryptoMonitor{rpc: NewRPCClient()}
	if head, err := monitor.quorumFinalityHead(t.Context(), network); err != nil || head.Number != 120 {
		t.Fatalf("head = %+v, %v; want block 120", head, err)
	}
}

// An endpoint that disagrees after the quorum was reached still counts.
func TestLateDisagreementIsCounted(t *testing.T) {
	a, b, forked := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	forked.fork = 1
	forkedURL := interceptEndpoint(t, forked.serve(t), func(body string) bool {
		if strings.Contains(body, "eth_getBlockByNumber") {
			time.Sleep(time.Second)
		}
		return true
	})
	network := configureQuorumEndpoints(t, forkedURL, a.serve(t), b.serve(t))
	monitor := &CryptoMonitor{rpc: NewRPCClient()}
	before := testutil.ToFloat64(cryptoRPCDisagreements)
	started := time.Now()
	if block, err := monitor.rpcBlockByNumber(t.Context(), network, 110, false); err != nil || block.Hash != a.blockHash(110) {
		t.Fatalf("block = %+v, %v", block, err)
	}
	if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
		t.Errorf("the agreed answer took %s, as long as the slow endpoint", elapsed)
	}
	for deadline := time.Now().Add(3 * time.Second); testutil.ToFloat64(cryptoRPCDisagreements) == before; {
		if time.Now().After(deadline) {
			t.Fatal("late disagreement was not counted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A network whose endpoint is silent costs a reconciler pass one timeout, not one per settlement.
func TestX402PassWaitsOncePerSilentNetwork(t *testing.T) {
	var asked atomic.Int64
	chain := newFakeChain(120)
	silentURL := interceptEndpoint(t, chain.serve(t), func(string) bool { asked.Add(1); return false })
	silent := configureEndpoints(t, Networks["base"], silentURL)
	healthy := configureQuorumEndpoints(t, chain.serve(t))
	reconciler := &X402Reconciler{rpc: &RPCClient{silenceLimit: 200 * time.Millisecond}}
	for range 5 {
		if _, err := reconciler.getTransactionReceipt(t.Context(), silent, "0xabc"); err == nil {
			t.Fatal("receipt from a silent endpoint")
		}
		if _, err := reconciler.hasReachedFinalizedHead(t.Context(), silent, 5); err == nil {
			t.Fatal("finalized head from a silent endpoint")
		}
	}
	if got := asked.Load(); got != 1 {
		t.Errorf("silent endpoint asked %d times in one pass, want once", got)
	}
	if reached, err := reconciler.hasReachedFinalizedHead(t.Context(), healthy, 5); err != nil || !reached {
		t.Errorf("healthy network = %t, %v; want it unaffected", reached, err)
	}
}
