package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeChain is an in-memory EVM JSON-RPC endpoint for scanner tests. It serves
// single and batched requests for the methods the deposit scanner uses. Every
// block's hash is derived from its number and fork, so two fakeChains on the
// same fork agree on every header and differ only in the facts a test gives
// them.
type fakeChain struct {
	mu        sync.Mutex
	chainID   int64
	finalized int64
	fork      byte
	txs       map[int64][]rpcTransaction
	receipts  map[string]string
	logs      []rpcLog
	balances  map[string]*big.Int
	nonces    map[string]int64
	calls     map[string]int
}

func newFakeChain(finalized int64) *fakeChain {
	return &fakeChain{
		chainID:   Networks["base-sepolia"].ChainID,
		finalized: finalized,
		txs:       map[int64][]rpcTransaction{},
		receipts:  map[string]string{},
		balances:  map[string]*big.Int{},
		nonces:    map[string]int64{},
		calls:     map[string]int{},
	}
}

func (f *fakeChain) blockHash(number int64) string {
	return fmt.Sprintf("0x%062x%02x", number, f.fork)
}

func (f *fakeChain) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer request.Body.Close()
		body, err := io.ReadAll(request.Body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		type rpcRequest struct {
			ID     int               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		trimmed := strings.TrimSpace(string(body))
		if strings.HasPrefix(trimmed, "[") {
			var requests []rpcRequest
			if err := json.Unmarshal(body, &requests); err != nil {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			responses := make([]map[string]any, 0, len(requests))
			for _, req := range requests {
				responses = append(responses, f.respond(req.ID, req.Method, req.Params))
			}
			_ = json.NewEncoder(writer).Encode(responses)
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(writer).Encode(f.respond(req.ID, req.Method, req.Params))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func (f *fakeChain) respond(id int, method string, params []json.RawMessage) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method]++
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	result, err := f.result(method, params)
	if err != nil {
		response["error"] = map[string]any{"code": -32000, "message": err.Error()}
		return response
	}
	response["result"] = result
	return response
}

func (f *fakeChain) result(method string, params []json.RawMessage) (any, error) {
	stringParam := func(index int) string {
		var value string
		if index < len(params) {
			_ = json.Unmarshal(params[index], &value)
		}
		return value
	}
	switch method {
	case "eth_chainId":
		return fmt.Sprintf("0x%x", f.chainID), nil
	case "eth_blockNumber":
		return fmt.Sprintf("0x%x", f.finalized+10), nil
	case "eth_getBlockByNumber":
		tag := stringParam(0)
		number := f.finalized
		if tag != "finalized" {
			number = parseHexInt64(tag)
		}
		full := false
		if len(params) > 1 {
			_ = json.Unmarshal(params[1], &full)
		}
		block := map[string]any{
			"number": fmt.Sprintf("0x%x", number), "hash": f.blockHash(number),
			"parentHash": f.blockHash(number - 1), "timestamp": "0x1",
		}
		if full {
			txs := f.txs[number]
			if txs == nil {
				txs = []rpcTransaction{}
			}
			block["transactions"] = txs
		} else {
			hashes := []string{}
			for _, tx := range f.txs[number] {
				hashes = append(hashes, tx.Hash)
			}
			block["transactions"] = hashes
		}
		return block, nil
	case "eth_getLogs":
		var filter struct {
			FromBlock string `json:"fromBlock"`
			ToBlock   string `json:"toBlock"`
		}
		if len(params) > 0 {
			_ = json.Unmarshal(params[0], &filter)
		}
		from, to := parseHexInt64(filter.FromBlock), parseHexInt64(filter.ToBlock)
		logs := []rpcLog{}
		for _, log := range f.logs {
			if number := parseHexInt64(log.BlockNumber); number >= from && number <= to {
				logs = append(logs, log)
			}
		}
		return logs, nil
	case "eth_getTransactionReceipt":
		hash := stringParam(0)
		for number, txs := range f.txs {
			for _, tx := range txs {
				if tx.Hash != hash {
					continue
				}
				status, ok := f.receipts[hash]
				if !ok {
					status = "0x1"
				}
				return map[string]any{
					"transactionHash": hash, "status": status, "to": tx.To,
					"blockNumber": fmt.Sprintf("0x%x", number), "blockHash": f.blockHash(number),
				}, nil
			}
		}
		return nil, nil
	case "eth_getBalance":
		balance := f.balances[strings.ToLower(stringParam(0))]
		if balance == nil {
			balance = new(big.Int)
		}
		return "0x" + balance.Text(16), nil
	case "eth_getTransactionCount":
		return fmt.Sprintf("0x%x", f.nonces[strings.ToLower(stringParam(0))]), nil
	}
	return nil, fmt.Errorf("method %s is not served", method)
}

func (f *fakeChain) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func fakeUSDCTransferLog(network NetworkConfig, to string, amount int64, block int64, chain *fakeChain) rpcLog {
	return rpcLog{
		Address: network.USDCContract,
		Topics: []string{
			"0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef",
			"0x" + strings.Repeat("0", 24) + strings.Repeat("ab", 20),
			"0x" + strings.Repeat("0", 24) + strings.TrimPrefix(to, "0x"),
		},
		Data:        fmt.Sprintf("0x%064x", amount),
		BlockNumber: fmt.Sprintf("0x%x", block),
		BlockHash:   chain.blockHash(block),
		TxHash:      fmt.Sprintf("0x%064x", block*1000+7),
		LogIndex:    "0x0",
	}
}
