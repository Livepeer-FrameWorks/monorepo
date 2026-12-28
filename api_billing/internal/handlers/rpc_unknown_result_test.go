package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const (
	wordZero = `"0x0000000000000000000000000000000000000000000000000000000000000000"`
	wordOne  = `"0x0000000000000000000000000000000000000000000000000000000000000001"`
)

// rawRPCEndpoint serves network and answers each method with the given raw
// JSON result. A method mapped to "" gets a reply without a result.
func rawRPCEndpoint(t *testing.T, network NetworkConfig, results map[string]string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		type call struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		answer := func(item call) string {
			result, ok := results[item.Method]
			if !ok && item.Method == "eth_chainId" {
				result = fmt.Sprintf(`"0x%x"`, network.ChainID)
			}
			if result == "" {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d}`, item.ID)
			}
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, item.ID, result)
		}
		var batch []call
		if json.Unmarshal(body, &batch) == nil {
			answers := make([]string, len(batch))
			for i, item := range batch {
				answers[i] = answer(item)
			}
			_, _ = io.WriteString(writer, "["+strings.Join(answers, ",")+"]")
			return
		}
		var single call
		_ = json.Unmarshal(body, &single)
		_, _ = io.WriteString(writer, answer(single))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

const (
	unknownPayer = "0x1111111111111111111111111111111111111111"
	unknownNonce = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// Only a complete boolean word says whether an authorization was used.
func TestAuthorizationStateWithoutABooleanIsUnknown(t *testing.T) {
	logger, _ := logtest.NewNullLogger()
	base := Networks["base"]
	read := func(t *testing.T, result string) map[string]func() (bool, error) {
		network := configureEndpoints(t, base, rawRPCEndpoint(t, base, map[string]string{"eth_call": result}))
		reconciler := &X402Reconciler{rpc: NewRPCClient(), logger: logger}
		handler := &X402Handler{rpc: NewRPCClient(), logger: logger}
		return map[string]func() (bool, error){
			"reconciler": func() (bool, error) {
				return reconciler.callAuthorizationState(t.Context(), network, unknownPayer, unknownNonce)
			},
			"verification": func() (bool, error) {
				return handler.checkNonceUsed(t.Context(), network, unknownPayer, unknownNonce)
			},
		}
	}
	for name, result := range map[string]string{
		"no result": "", "null": "null", "empty": `""`, "empty bytes": `"0x"`, "short": `"0x1"`,
		"not a boolean": `"0x0000000000000000000000000000000000000000000000000000000000000002"`,
		"not hex":       `"0x` + strings.Repeat("zz", 32) + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			for reader, call := range read(t, result) {
				if used, err := call(); err == nil {
					t.Errorf("%s read %q as used=%t, want unknown", reader, result, used)
				}
			}
		})
	}
	for result, want := range map[string]bool{wordZero: false, wordOne: true} {
		for reader, call := range read(t, result) {
			if used, err := call(); err != nil || used != want {
				t.Errorf("%s read %s as %t, %v; want %t", reader, result, used, err, want)
			}
		}
	}
}

// With several endpoints an authorization counts as used only when a quorum says so.
func TestAuthorizationStateNeedsTheEndpointQuorum(t *testing.T) {
	logger, _ := logtest.NewNullLogger()
	base := Networks["base"]
	endpoint := func(result string) string {
		return rawRPCEndpoint(t, base, map[string]string{"eth_call": result})
	}
	for name, test := range map[string]struct {
		answers []string
		used    bool
		unknown bool
	}{
		"one of three says used":  {answers: []string{wordOne, wordZero, wordZero}},
		"two of three say used":   {answers: []string{wordOne, wordZero, wordOne}, used: true},
		"one used, others broken": {answers: []string{wordOne, "", "null"}, unknown: true},
		"two disagree":            {answers: []string{wordOne, wordZero}, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			urls := make([]string, len(test.answers))
			for i, answer := range test.answers {
				urls[i] = endpoint(answer)
			}
			network := configureEndpoints(t, base, urls...)
			reconciler := &X402Reconciler{rpc: NewRPCClient(), logger: logger}
			used, err := reconciler.callAuthorizationState(t.Context(), network, unknownPayer, unknownNonce)
			if (err != nil) != test.unknown || used != test.used {
				t.Fatalf("used = %t, %v; want used %t, unknown %t", used, err, test.used, test.unknown)
			}
		})
	}
}

func rawReceipt(fields string) string {
	return `{"blockNumber":"0x10","blockHash":"0x` + strings.Repeat("a", 64) + `","gasUsed":"0x5208","logs":[]` + fields + `}`
}

// A receipt without a readable outcome is neither a revert nor a success, and
// a reply without a result is not a missing transaction. Only null is.
func TestReceiptWithoutAnOutcomeIsUnknown(t *testing.T) {
	logger, _ := logtest.NewNullLogger()
	base := Networks["base"]
	read := func(t *testing.T, result string) (*TransactionReceipt, error) {
		network := configureEndpoints(t, base, rawRPCEndpoint(t, base, map[string]string{"eth_getTransactionReceipt": result}))
		return (&X402Reconciler{rpc: NewRPCClient(), logger: logger}).getTransactionReceipt(t.Context(), network, "0xabc")
	}
	for name, result := range map[string]string{
		"no result": "", "no status": rawReceipt(""), "empty status": rawReceipt(`,"status":""`),
		"other status": rawReceipt(`,"status":"0x2"`), "malformed status": rawReceipt(`,"status":"ok"`),
		"no block":      `{"status":"0x1","blockHash":"0x` + strings.Repeat("a", 64) + `"}`,
		"no block hash": `{"status":"0x0","blockNumber":"0x10"}`,
	} {
		if receipt, err := read(t, result); err == nil {
			t.Errorf("%s: receipt = %+v, want unknown", name, receipt)
		}
	}
	if receipt, err := read(t, "null"); err != nil || receipt != nil {
		t.Errorf("null receipt = %+v, %v; want not mined", receipt, err)
	}
	for _, status := range []string{"0x0", "0x1"} {
		if receipt, err := read(t, rawReceipt(`,"status":"`+status+`"`)); err != nil || receipt == nil || receipt.Status != status {
			t.Errorf("status %s: receipt = %+v, %v", status, receipt, err)
		}
	}
}

// A deposit whose amount, receipt or position cannot be read fails the batch,
// which is scanned again. It is never skipped.
func TestScannerFailsOnUnreadableDeposits(t *testing.T) {
	logger, _ := logtest.NewNullLogger()
	addresses := map[string]struct{}{quorumTestAddress: {}}
	for name, damage := range map[string]func(*fakeChain, NetworkConfig){
		"log amount": func(chain *fakeChain, network NetworkConfig) {
			log := fakeUSDCTransferLog(network, quorumTestAddress, 5, 105, chain)
			log.Data = "0x"
			chain.logs = append(chain.logs, log)
		},
		"log block": func(chain *fakeChain, network NetworkConfig) {
			log := fakeUSDCTransferLog(network, quorumTestAddress, 5, 105, chain)
			log.LogIndex = ""
			chain.logs = append(chain.logs, log)
		},
		"native value": func(chain *fakeChain, _ NetworkConfig) {
			chain.txs[106] = []rpcTransaction{{Hash: "0x01", From: quorumTestAddress, To: quorumTestAddress, Value: ""}}
		},
		"native receipt status": func(chain *fakeChain, _ NetworkConfig) {
			chain.txs[106] = []rpcTransaction{{Hash: "0x01", From: quorumTestAddress, To: quorumTestAddress, Value: "0x5"}}
			chain.receipts["0x01"] = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(120)
			url := chain.serve(t)
			network := configureQuorumEndpoints(t, url)
			damage(chain, network)
			monitor := &CryptoMonitor{rpc: NewRPCClient(), logger: logger}
			if batch, err := monitor.scanEndpointBatch(t.Context(), url, network, 100, 110, addresses); err == nil {
				t.Fatalf("batch with %d events, want an error", len(batch.events))
			}
		})
	}
}

// A top-up whose receipt has no readable outcome may still have succeeded, so
// it stays unconfirmed and in flight.
func TestFundingReceiptWithoutAnOutcomeIsUnknown(t *testing.T) {
	arbitrum := Networks["arbitrum"]
	for name, result := range map[string]string{"no status": `{}`, "malformed status": `{"status":"ok"}`, "no result": ""} {
		monitor := &LivepeerDepositMonitor{rpcEndpoint: rawRPCEndpoint(t, arbitrum, map[string]string{"eth_getTransactionReceipt": result})}
		if mined, outcome, err := monitor.fundingReceipt(t.Context(), "0xabc"); err == nil || mined {
			t.Errorf("%s: mined=%t outcome=%v err=%v, want unknown", name, mined, outcome, err)
		}
	}
}

// A top-up is not signed with a nonce or gas price that could not be read.
func TestFundingStopsOnUnreadableNonceOrGasPrice(t *testing.T) {
	arbitrum := Networks["arbitrum"]
	for _, method := range []string{"eth_getTransactionCount", "eth_gasPrice"} {
		for _, bad := range []string{"", "null", `""`, `"0x"`, `"latest"`} {
			results := map[string]string{
				"eth_getTransactionCount": `"0x0"`, "eth_gasPrice": `"0x1"`, "eth_estimateGas": `"0x186a0"`,
				"eth_sendRawTransaction": `"0x` + strings.Repeat("ab", 32) + `"`,
			}
			results[method] = bad
			monitor := &LivepeerDepositMonitor{
				gasWalletPrivKey: testFundingPrivateKey, gasWalletAddress: unknownPayer,
				rpcEndpoint: rawRPCEndpoint(t, arbitrum, results), receiptTimeout: 20 * time.Millisecond, receiptPollInterval: time.Millisecond,
			}
			txHash, err := monitor.sendTicketBrokerFunding(t.Context(), unknownPayer, big.NewInt(1), big.NewInt(1))
			if err == nil || txHash != "" {
				t.Errorf("%s = %s: sent %q, %v; want no transaction", method, bad, txHash, err)
			}
		}
	}
}

// An unreadable balance is not a zero balance.
func TestGasWalletBalanceWithoutAQuantityIsUnknown(t *testing.T) {
	base := Networks["base"]
	for _, bad := range []string{"", "null", `""`, `"0x"`, `"none"`} {
		appconfigtest.Set(t, base.RPCEndpointEnv, rawRPCEndpoint(t, base, map[string]string{"eth_getBalance": bad}))
		if balance, err := (&GasWalletMonitor{address: unknownPayer}).getBalance(base); err == nil {
			t.Errorf("balance %s read as %s wei, want unknown", bad, balance.BalanceWei)
		}
	}
}
