package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const quorumTestAddress = "0x00000000000000000000000000000000000000d1"

// configureQuorumEndpoints points base-sepolia at the given endpoints: the
// first as the single-endpoint setting, all of them as the endpoint list.
func configureQuorumEndpoints(t *testing.T, urls ...string) NetworkConfig {
	t.Helper()
	return configureEndpoints(t, Networks["base-sepolia"], urls...)
}

func configureEndpoints(t *testing.T, network NetworkConfig, urls ...string) NetworkConfig {
	t.Helper()
	appconfigtest.Set(t, network.RPCEndpointEnv, urls[0])
	appconfigtest.Set(t, network.RPCEndpointEnv+"S", strings.Join(urls, ","))
	return network
}

func expectCursorOnlyCommit(mock sqlmock.Sqlmock, network string, from, to, safeHead int64, hash string) {
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE purser.crypto_scan_cursors").
		WithArgs(to, hash, safeHead, network, from).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
}

// One endpoint reporting a USDC transfer and a native transfer that the other
// two endpoints do not report must not produce a deposit record.
func TestScanBatchRecordsOnlyDepositsAQuorumOfEndpointsReports(t *testing.T) {
	liar, honestA, honestB := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	network := configureQuorumEndpoints(t, liar.serve(t), honestA.serve(t), honestB.serve(t))
	liar.logs = append(liar.logs, fakeUSDCTransferLog(network, quorumTestAddress, 5_000_000, 105, liar))
	liar.txs[106] = []rpcTransaction{{Hash: fmt.Sprintf("0x%064x", 106), From: "0x" + strings.Repeat("ab", 20), To: quorumTestAddress, Value: "0xde0b6b3a7640000"}}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCursorOnlyCommit(mock, network.Name, 100, 110, 110, honestA.blockHash(110))
	monitor := &CryptoMonitor{db: db, rpc: NewRPCClient()}
	addresses := map[string]struct{}{quorumTestAddress: {}}
	if _, err := monitor.scanBatch(context.Background(), network, 100, 110, addresses); err != nil {
		t.Fatalf("scanBatch recorded deposits only one of three endpoints reported: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A deposit reported by two of three endpoints is recorded.
func TestScanBatchRecordsDepositsAMajorityReports(t *testing.T) {
	honestA, honestB, stale := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	network := configureQuorumEndpoints(t, honestA.serve(t), honestB.serve(t), stale.serve(t))
	for _, chain := range []*fakeChain{honestA, honestB} {
		chain.logs = append(chain.logs, fakeUSDCTransferLog(network, quorumTestAddress, 5_000_000, 105, chain))
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	log := honestA.logs[0]
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO purser.crypto_deposit_events").
		WithArgs(network.Name, "USDC", log.TxHash, int64(0), int64(105), honestA.blockHash(105),
			"0x"+strings.Repeat("ab", 20), quorumTestAddress, "5000000").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE purser.crypto_scan_cursors").
		WithArgs(int64(110), honestA.blockHash(110), int64(110), network.Name, int64(100)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	monitor := &CryptoMonitor{db: db, rpc: NewRPCClient()}
	if _, err := monitor.scanBatch(context.Background(), network, 100, 110, map[string]struct{}{quorumTestAddress: {}}); err != nil {
		t.Fatalf("scanBatch: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// With two endpoints both must agree; a disagreement commits nothing and is
// reported as a quorum failure so the batch is retried on a later tick.
func TestScanBatchWithoutQuorumCommitsNothing(t *testing.T) {
	reporting, silent := newFakeChain(120), newFakeChain(120)
	network := configureQuorumEndpoints(t, reporting.serve(t), silent.serve(t))
	reporting.logs = append(reporting.logs, fakeUSDCTransferLog(network, quorumTestAddress, 5_000_000, 105, reporting))

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	monitor := &CryptoMonitor{db: db, rpc: NewRPCClient()}
	_, err = monitor.scanBatch(context.Background(), network, 100, 110, map[string]struct{}{quorumTestAddress: {}})
	if err == nil {
		t.Fatal("scanBatch committed facts two endpoints disagree on")
	}
	if got := cryptoScannerErrorReason(err); got != "quorum" {
		t.Fatalf("reason = %q (%v), want quorum", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A native transfer whose receipt failed moved no value and is not recorded.
func TestScanBatchSkipsNativeTransferWithFailedReceipt(t *testing.T) {
	chain := newFakeChain(120)
	network := configureQuorumEndpoints(t, chain.serve(t))
	hash := fmt.Sprintf("0x%064x", 106)
	chain.txs[106] = []rpcTransaction{{Hash: hash, From: "0x" + strings.Repeat("ab", 20), To: quorumTestAddress, Value: "0xde0b6b3a7640000"}}
	chain.receipts[hash] = "0x0"

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCursorOnlyCommit(mock, network.Name, 100, 110, 110, chain.blockHash(110))
	monitor := &CryptoMonitor{db: db, rpc: NewRPCClient()}
	if _, err := monitor.scanBatch(context.Background(), network, 100, 110, map[string]struct{}{quorumTestAddress: {}}); err != nil {
		t.Fatalf("scanBatch recorded a reverted native transfer: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The finalized head used is the highest block a quorum has finalized, and its
// hash must be agreed by a quorum.
func TestQuorumFinalityHead(t *testing.T) {
	ahead, behind, lagging := newFakeChain(130), newFakeChain(120), newFakeChain(90)
	network := configureQuorumEndpoints(t, ahead.serve(t), behind.serve(t), lagging.serve(t))
	monitor := &CryptoMonitor{rpc: NewRPCClient()}
	head, err := monitor.quorumFinalityHead(context.Background(), network)
	if err != nil {
		t.Fatalf("quorumFinalityHead: %v", err)
	}
	if head.Number != 120 || head.Hash != behind.blockHash(120) {
		t.Fatalf("head = %+v, want block 120 finalized by two of three endpoints", head)
	}

	forkA, forkB, forkC := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	forkB.fork, forkC.fork = 1, 2
	network = configureQuorumEndpoints(t, forkA.serve(t), forkB.serve(t), forkC.serve(t))
	if _, err := monitor.quorumFinalityHead(context.Background(), network); err == nil || cryptoScannerErrorReason(err) != "quorum" {
		t.Fatalf("three different finalized hashes = %v, want a quorum failure", err)
	}
}

func TestNetworkRPCEndpoints(t *testing.T) {
	network := Networks["base-sepolia"]
	single, list := network.RPCEndpointEnv, network.RPCEndpointEnv+"S"
	tests := map[string]struct {
		single, list string
		want         []string
	}{
		"defaults are several independent providers": {want: DefaultRPCEndpointPools[list]},
		"single endpoint alone":                      {single: "https://one.example", want: []string{"https://one.example"}},
		"list with the single endpoint deduplicated": {
			single: "https://one.example", list: "https://two.example, https://one.example\nhttps://three.example",
			want: []string{"https://two.example", "https://one.example", "https://three.example"},
		},
		"single endpoint is added to the list": {
			single: "https://one.example", list: "https://two.example,https://three.example",
			want: []string{"https://two.example", "https://three.example", "https://one.example"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			appconfigtest.Set(t, single, test.single)
			appconfigtest.Set(t, list, test.list)
			got := network.GetRPCEndpoints()
			if strings.Join(got, " ") != strings.Join(test.want, " ") {
				t.Fatalf("endpoints = %v, want %v", got, test.want)
			}
		})
	}
	if len(DefaultRPCEndpointPools[list]) < 3 {
		t.Fatalf("default pool %v has fewer than three endpoints", DefaultRPCEndpointPools[list])
	}
	for endpoints, want := range map[int]int{1: 1, 2: 2, 3: 2, 4: 3, 5: 3} {
		if got := rpcQuorumSize(endpoints); got != want {
			t.Fatalf("quorum of %d endpoints = %d, want %d", endpoints, got, want)
		}
	}
}

// Endpoints serving another chain are excluded from the quorum. Two testnet
// endpoints that agree on a transfer must not outvote the one endpoint on the
// configured chain, and with one of three endpoints left no quorum remains, so
// nothing is recorded.
func TestScanBatchExcludesEndpointsOnAnotherChainFromQuorum(t *testing.T) {
	honest, wrongA, wrongB := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	wrongA.chainID, wrongB.chainID = Networks["arbitrum-sepolia"].ChainID, Networks["arbitrum-sepolia"].ChainID
	network := configureQuorumEndpoints(t, honest.serve(t), wrongA.serve(t), wrongB.serve(t))
	for _, chain := range []*fakeChain{wrongA, wrongB} {
		chain.logs = append(chain.logs, fakeUSDCTransferLog(network, quorumTestAddress, 5_000_000, 105, chain))
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	logger, hook := logtest.NewNullLogger()
	monitor := &CryptoMonitor{db: db, logger: logger, rpc: NewRPCClient()}
	if err := monitor.verifyRPCChainID(context.Background(), network); err == nil {
		t.Fatal("chain check passed with two of three endpoints on another chain")
	}
	if _, err := monitor.scanBatch(context.Background(), network, 100, 110, map[string]struct{}{quorumTestAddress: {}}); err == nil {
		t.Fatal("scanBatch recorded a transfer only endpoints on another chain reported")
	} else if got := cryptoScannerErrorReason(err); got != "quorum" {
		t.Fatalf("reason = %q (%v), want quorum", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got := logMessages(hook, logrus.WarnLevel, "Excluding crypto RPC endpoint that serves another chain"); got != 2 {
		t.Fatalf("exclusion warnings = %d, want one per mismatched endpoint", got)
	}
	if got := honest.callCount("eth_chainId"); got != 1 {
		t.Fatalf("eth_chainId calls to the matching endpoint = %d, want its verification cached", got)
	}
}

// One mismatched endpoint of three leaves a quorum of two matching endpoints.
func TestQuorumHoldsWithOneEndpointOnAnotherChain(t *testing.T) {
	honestA, honestB, wrong := newFakeChain(120), newFakeChain(120), newFakeChain(120)
	wrong.chainID = Networks["arbitrum-sepolia"].ChainID
	network := configureQuorumEndpoints(t, honestA.serve(t), honestB.serve(t), wrong.serve(t))
	logger, _ := logtest.NewNullLogger()
	monitor := &CryptoMonitor{logger: logger, rpc: NewRPCClient()}
	head, err := monitor.quorumFinalityHead(context.Background(), network)
	if err != nil || head.Number != 120 {
		t.Fatalf("finality head = %+v, %v; want block 120 from the two matching endpoints", head, err)
	}
	if got := wrong.callCount("eth_getBlockByNumber"); got != 0 {
		t.Fatalf("mismatched endpoint was read %d times", got)
	}
}
