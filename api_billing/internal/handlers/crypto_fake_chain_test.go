package handlers

import (
	"encoding/json"
	"errors"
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

	// internal is native value that reached an address through a contract call:
	// it changes the balance and appears in no transaction list.
	internal map[int64]map[string]int64
	// codes is the bytecode an account carries from genesis on.
	codes map[string]string
	// stateBlocks is how many blocks behind the finalized head state is still
	// served; 0 serves state of every block.
	stateBlocks int64
	// otherHashes replaces the hash of single blocks.
	otherHashes map[int64]string
	// batchBytes is the total result size after which the remaining calls of a
	// batch are refused, as go-ethereum does; 0 is no limit.
	batchBytes int
	// blockPadding makes a full block larger by the returned number of bytes.
	blockPadding func(number int64) int
	// logRange is the most blocks one eth_getLogs call may span; 0 is no limit.
	logRange int64
	// intercept may answer an HTTP request itself; it returns true if it did.
	intercept func(writer http.ResponseWriter, body string) bool
	requests  int
}

// fakeRPCError is a JSON-RPC error a fakeChain answers with a chosen code.
type fakeRPCError struct {
	code    int
	message string
}

func (e fakeRPCError) Error() string { return e.message }

func newFakeChain(finalized int64) *fakeChain {
	return &fakeChain{
		chainID:   Networks["base-sepolia"].ChainID,
		finalized: finalized,
		txs:       map[int64][]rpcTransaction{},
		receipts:  map[string]string{},
		balances:  map[string]*big.Int{},
		nonces:    map[string]int64{},
		calls:     map[string]int{},
		internal:  map[int64]map[string]int64{},
		codes:     map[string]string{},
	}
}

func (f *fakeChain) blockHash(number int64) string {
	if hash, ok := f.otherHashes[number]; ok {
		return hash
	}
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
		f.mu.Lock()
		f.requests++
		intercept := f.intercept
		f.mu.Unlock()
		if intercept != nil && intercept(writer, string(body)) {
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
			size := 0
			for _, req := range requests {
				if f.batchBytes > 0 && size > f.batchBytes {
					responses = append(responses, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32003, "message": "response too large"}})
					continue
				}
				response := f.respond(req.ID, req.Method, req.Params)
				if result, ok := response["result"]; ok && f.batchBytes > 0 {
					encoded, _ := json.Marshal(result)
					size += len(encoded)
				}
				responses = append(responses, response)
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
		code := -32000
		var coded fakeRPCError
		if errors.As(err, &coded) {
			code = coded.code
		}
		response["error"] = map[string]any{"code": code, "message": err.Error()}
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
			f.calls["full block"]++
			if f.blockPadding != nil {
				block["padding"] = strings.Repeat("0", f.blockPadding(number))
			}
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
		if f.logRange > 0 && to-from+1 > f.logRange {
			return nil, fakeRPCError{code: -32602, message: fmt.Sprintf("Block range limit exceeded: %d", f.logRange)}
		}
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
	case "eth_getBalance", "eth_getTransactionCount", "eth_getCode":
		address, block := strings.ToLower(stringParam(0)), parseHexInt64(stringParam(1))
		if f.stateBlocks > 0 && block < f.finalized-f.stateBlocks {
			return nil, fakeRPCError{code: -32000, message: "missing trie node: state is not available"}
		}
		balance, nonce := f.stateAt(address, block)
		switch method {
		case "eth_getBalance":
			return "0x" + balance.Text(16), nil
		case "eth_getTransactionCount":
			return fmt.Sprintf("0x%x", nonce), nil
		}
		if code := f.codes[address]; code != "" {
			return code, nil
		}
		return "0x", nil
	}
	return nil, fmt.Errorf("method %s is not served", method)
}

// stateAt is the account's balance and nonce after the block: what balances and
// nonces give it, plus its transactions and internal transfers so far.
func (f *fakeChain) stateAt(address string, block int64) (*big.Int, int64) {
	balance, nonce := new(big.Int), f.nonces[address]
	if start := f.balances[address]; start != nil {
		balance.Set(start)
	}
	for number, txs := range f.txs {
		if number > block {
			continue
		}
		for _, tx := range txs {
			value, _ := new(big.Int).SetString(strings.TrimPrefix(tx.Value, "0x"), 16)
			moved := f.receipts[tx.Hash] != "0x0"
			if strings.EqualFold(tx.From, address) {
				nonce++
				if moved {
					balance.Sub(balance, value)
				}
			}
			if strings.EqualFold(tx.To, address) && moved {
				balance.Add(balance, value)
			}
		}
	}
	for number, amounts := range f.internal {
		if number <= block {
			balance.Add(balance, big.NewInt(amounts[address]))
		}
	}
	return balance, nonce
}

// transfer adds a native transfer to the block and returns its hash.
func (f *fakeChain) transfer(block int64, from, to string, amount int64) string {
	hash := fmt.Sprintf("0x%064x", block*1000+int64(len(f.txs[block])))
	f.txs[block] = append(f.txs[block], rpcTransaction{Hash: hash, From: from, To: to, Value: fmt.Sprintf("0x%x", amount)})
	return hash
}

// requestCount is the number of HTTP requests served so far.
func (f *fakeChain) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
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
