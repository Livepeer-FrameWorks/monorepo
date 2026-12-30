package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func blockBatch(from int64, blocks []rpcBlock) []RPCBatchCall {
	calls := make([]RPCBatchCall, len(blocks))
	for index := range blocks {
		calls[index] = RPCBatchCall{
			Method: "eth_getBlockByNumber", Params: []any{fmt.Sprintf("0x%x", from+int64(index)), true}, Result: &blocks[index],
		}
	}
	return calls
}

// Blocks of very different sizes: the endpoint answers the first calls of a
// batch and refuses the rest once the results pass its limit. Every block
// arrives, and the calls already answered are not repeated.
func TestBatchCallContinuesAfterASizeRefusal(t *testing.T) {
	chain := newFakeChain(1000)
	chain.batchBytes = 50_000
	chain.blockPadding = func(number int64) int { return int(number*7919%13) * 1500 }
	url := chain.serve(t)
	blocks := make([]rpcBlock, 100)
	if err := NewRPCClient().BatchCallEndpoint(t.Context(), url, blockBatch(500, blocks)); err != nil {
		t.Fatalf("batch of 100 blocks over the response limit: %v", err)
	}
	for index, block := range blocks {
		if block.Hash != chain.blockHash(500+int64(index)) {
			t.Fatalf("block %d = %q", 500+index, block.Hash)
		}
	}
	if got := chain.callCount("full block"); got != 100 {
		t.Errorf("endpoint served %d blocks for 100, want each once", got)
	}
	if got := chain.requestCount(); got > 40 {
		t.Errorf("%d requests for 100 blocks", got)
	}
}

// Endpoints refuse a batch for its size in different ways; each is answered
// with smaller batches, down to a single call.
func TestBatchCallSplitsEverySizeRefusal(t *testing.T) {
	refusals := map[string]struct {
		status int
		body   string
	}{
		"HTTP 413":                         {status: http.StatusRequestEntityTooLarge, body: "Content Too Large"},
		"whole response, limit exceeded":   {status: http.StatusOK, body: `{"jsonrpc":"2.0","id":null,"error":{"code":-32005,"message":"response size limit"}}`},
		"whole response, batch too large":  {status: http.StatusOK, body: `[{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"batch too large"}}]`},
		"batch count in an HTTP 500 error": {status: http.StatusInternalServerError, body: `{"code":31,"error":{"code":31,"message":"Batch of more than 3 requests are not allowed"}}`},
	}
	for name, refusal := range refusals {
		for _, accepted := range []int{3, 0} {
			t.Run(fmt.Sprintf("%s, %d accepted", name, accepted), func(t *testing.T) {
				chain := newFakeChain(1000)
				chain.intercept = func(writer http.ResponseWriter, body string) bool {
					if strings.Count(body, `"method"`) <= accepted {
						return false
					}
					writer.WriteHeader(refusal.status)
					_, _ = io.WriteString(writer, refusal.body)
					return true
				}
				url := chain.serve(t)
				blocks := make([]rpcBlock, 20)
				err := NewRPCClient().BatchCallEndpoint(t.Context(), url, blockBatch(500, blocks))
				if accepted == 0 {
					if err == nil {
						t.Fatal("a call refused on its own succeeded")
					}
					if got := chain.requestCount(); got > 8 {
						t.Errorf("%d requests before giving up on one call", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("batch: %v", err)
				}
				for index, block := range blocks {
					if block.Hash != chain.blockHash(500+int64(index)) {
						t.Fatalf("block %d = %q", 500+index, block.Hash)
					}
				}
			})
		}
	}
}

// Rate limits, refused credentials, server failures and silence say nothing
// about the size of a batch: smaller ones only add load.
func TestBatchCallDoesNotSplitOtherFailures(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		reason string
	}{
		"HTTP 429":                      {status: 429, body: `{"error":{"code":429,"message":"Too Many Requests"}}`, reason: "rate_limited"},
		"rate limit in a batch element": {status: 200, body: `[{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"exceeded its compute units per second capacity"}}]`, reason: "rate_limited"},
		"rate limit as limit exceeded":  {status: 200, body: `[{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"daily request count exceeded, request rate limited"}}]`, reason: "rate_limited"},
		"HTTP 401":                      {status: 401, body: "no", reason: "authentication"},
		"HTTP 503":                      {status: 503, body: "no", reason: "provider_http"},
		"error of one call":             {status: 200, body: `[{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"missing trie node"}}]`, reason: "rpc_response"},
		"silence":                       {reason: "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, request.Body)
				if test.status == 0 {
					<-request.Context().Done()
					return
				}
				writer.WriteHeader(test.status)
				_, _ = io.WriteString(writer, test.body)
			}))
			t.Cleanup(server.Close)
			client := &RPCClient{silenceLimit: 200 * time.Millisecond}
			err := client.BatchCallEndpoint(t.Context(), server.URL, blockBatch(500, make([]rpcBlock, 20)))
			if err == nil {
				t.Fatal("refused batch succeeded")
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("%d requests, want one", got)
			}
			if got := cryptoScannerErrorReason(err); got != test.reason {
				t.Errorf("reason = %q (%v), want %q", got, err, test.reason)
			}
		})
	}
}

// A block that is refused on its own is reported as a size refusal.
func TestScannerNamesASizeRefusal(t *testing.T) {
	chain := newFakeChain(1000)
	chain.intercept = func(writer http.ResponseWriter, body string) bool {
		var calls []struct {
			ID int `json:"id"`
		}
		if json.Unmarshal([]byte(body), &calls) != nil {
			return false
		}
		answers := make([]map[string]any, len(calls))
		for index, call := range calls {
			answers[index] = map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": map[string]any{"code": -32003, "message": "response too large"}}
		}
		_ = json.NewEncoder(writer).Encode(answers)
		return true
	}
	err := NewRPCClient().BatchCallEndpoint(t.Context(), chain.serve(t), blockBatch(500, make([]rpcBlock, 4)))
	if got := cryptoScannerErrorReason(newCryptoScannerError("block_batch", err)); got != "response_too_large" {
		t.Fatalf("reason = %q (%v), want response_too_large", got, err)
	}
}

// Receipts are read with the same batches as blocks.
func TestReceiptsContinueAfterASizeRefusal(t *testing.T) {
	chain := newFakeChain(1000)
	chain.batchBytes = 2_000
	url := chain.serve(t)
	var transfers []observedDeposit
	for block := int64(100); block < 220; block++ {
		hash := chain.transfer(block, "0x"+strings.Repeat("ab", 20), quorumTestAddress, 5)
		if block%3 == 0 {
			chain.receipts[hash] = "0x0"
		}
		transfers = append(transfers, observedDeposit{TxHash: hash, BlockHash: chain.blockHash(block), To: quorumTestAddress})
	}
	monitor := &CryptoMonitor{rpc: NewRPCClient()}
	succeeded, err := monitor.endpointSucceededTransfers(t.Context(), url, transfers)
	if err != nil {
		t.Fatalf("receipts over the response limit: %v", err)
	}
	if len(succeeded) != 80 {
		t.Fatalf("%d successful transfers, want 80", len(succeeded))
	}
}

// One address cannot be split further, so a refused log query is split by
// blocks. Providers name the refusal differently.
func TestUSDCLogsOfOneAddressSplitByBlocks(t *testing.T) {
	network := Networks["base-sepolia"]
	for name, refusal := range map[string]fakeRPCError{
		"block range as invalid params": {-32602, "Block range limit exceeded"},
		"result count":                  {-32005, "query returned more than 10000 results"},
		"generic code":                  {-32000, "logs matched by query exceeds limit of 10000"},
		"range as invalid request":      {-32600, "you can make eth_getLogs requests with up to a 40 block range"},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(5000)
			for _, block := range []int64{1000, 1444, 1445, 1999} {
				chain.logs = append(chain.logs, fakeUSDCTransferLog(network, quorumTestAddress, block, block, chain))
			}
			url := chain.serve(t)
			chain.intercept = func(writer http.ResponseWriter, body string) bool {
				var call struct {
					Params []struct {
						FromBlock string `json:"fromBlock"`
						ToBlock   string `json:"toBlock"`
					} `json:"params"`
				}
				_ = json.Unmarshal([]byte(body), &call)
				if parseHexInt64(call.Params[0].ToBlock)-parseHexInt64(call.Params[0].FromBlock) < 40 {
					return false
				}
				_ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": refusal.code, "message": refusal.message}})
				return true
			}
			monitor := &CryptoMonitor{rpc: NewRPCClient()}
			events, err := monitor.scanUSDCLogs(t.Context(), url, network, 1000, 1999, map[string]struct{}{quorumTestAddress: {}})
			if err != nil {
				t.Fatalf("logs of one address over a refused range: %v", err)
			}
			found := map[int64]int{}
			for _, event := range events {
				found[event.BlockNumber]++
			}
			if len(events) != 4 || found[1000] != 1 || found[1444] != 1 || found[1445] != 1 || found[1999] != 1 {
				t.Fatalf("deposits by block = %v, want each of four once", found)
			}
			if got := chain.requestCount(); got > 80 {
				t.Errorf("%d requests for 1000 blocks in ranges of 40", got)
			}
		})
	}
}

// An unrecognized error is not split at once, which a failing provider would
// feel, but the next attempt asks for fewer blocks, so a refusal this code does
// not know cannot stop the scanner for good. The same holds for a query the
// endpoint never answers.
func TestUSDCLogsShrinkAfterAnUnknownRefusal(t *testing.T) {
	network := Networks["base-sepolia"]
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("silent=%t", silent), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				var call struct {
					Params []struct {
						FromBlock string `json:"fromBlock"`
						ToBlock   string `json:"toBlock"`
					} `json:"params"`
				}
				_ = json.NewDecoder(request.Body).Decode(&call)
				answer := `{"jsonrpc":"2.0","id":1,"result":[]}`
				if parseHexInt64(call.Params[0].ToBlock)-parseHexInt64(call.Params[0].FromBlock) >= 100 {
					if silent {
						<-request.Context().Done()
						return
					}
					answer = `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"nope"}}`
				}
				_, _ = io.WriteString(writer, answer)
			}))
			t.Cleanup(server.Close)
			monitor := &CryptoMonitor{rpc: &RPCClient{silenceLimit: 100 * time.Millisecond}}
			read := func() error {
				_, err := monitor.scanUSDCLogs(t.Context(), server.URL, network, 1, 800, map[string]struct{}{quorumTestAddress: {}})
				return err
			}
			for attempt := int32(1); attempt <= 3; attempt++ {
				if err := read(); err == nil || requests.Load() != attempt {
					t.Fatalf("attempt %d = %v after %d requests, want one refused request each", attempt, err, requests.Load())
				}
			}
			if err := read(); err != nil {
				t.Fatalf("a range the endpoint accepts was not reached: %v", err)
			}
		})
	}
}

func TestUSDCLogsAreNotSplitForRateLimitsOrRefusedAccess(t *testing.T) {
	network := Networks["base-sepolia"]
	for _, status := range []int{401, 403, 429, 503} {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			writer.WriteHeader(status)
			_, _ = io.WriteString(writer, `{"error":{"code":-32602,"message":"Archive requests require a personal token"}}`)
		}))
		t.Cleanup(server.Close)
		monitor := &CryptoMonitor{rpc: NewRPCClient()}
		if _, err := monitor.scanUSDCLogs(context.Background(), server.URL, network, 1, 1000, scannerAddresses(50)); err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP %d = %v", status, err)
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("HTTP %d: %d requests, want one", status, got)
		}
	}
}
