package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// RPCClient is a JSON-RPC 2.0 client over HTTP for EVM endpoints.
//
// One instance is shared across handlers that talk to the same endpoint pool
// (X402, price feeds, future on-chain readers).
//
// Every call ends by itself, whatever the caller's context allows: silenceLimit
// after the endpoint last sent something, and callLimit in total. The caller
// gets an error that wraps context.DeadlineExceeded.
type RPCClient struct {
	silenceLimit time.Duration
	callLimit    time.Duration
}

// A single answer arrives well within the silence limit. A batch of 100 full
// blocks can be tens of megabytes, so a transfer that still makes progress gets
// the longer call limit.
const (
	defaultRPCSilenceLimit = 15 * time.Second
	defaultRPCCallLimit    = time.Minute
)

// RPCBatchCall describes one element of a JSON-RPC batch. Result must be a
// non-nil pointer. Responses are matched by ID, not response-array order.
type RPCBatchCall struct {
	Method string
	Params any
	Result any
	// Err, when set, receives this call's own failure, and the batch goes on
	// with the others. A rate limit still ends the batch.
	Err *error
}

// failed keeps the call's own failure if the caller asked for it.
func (call RPCBatchCall) failed(err error) bool {
	if call.Err == nil {
		return false
	}
	*call.Err = err
	return true
}

// NewRPCClient returns an RPCClient. Requests use http.DefaultClient so test
// helpers that swap http.DefaultClient (see x402_conversion_test.go) continue
// to intercept.
func NewRPCClient() *RPCClient {
	return &RPCClient{silenceLimit: defaultRPCSilenceLimit, callLimit: defaultRPCCallLimit}
}

// post sends one JSON-RPC payload and returns the endpoint's response body.
func (c *RPCClient) post(ctx context.Context, rpcEndpoint string, payload []byte) ([]byte, error) {
	silenceLimit, callLimit := defaultRPCSilenceLimit, defaultRPCCallLimit
	if c != nil && c.silenceLimit > 0 {
		silenceLimit = c.silenceLimit
	}
	if c != nil && c.callLimit > 0 {
		callLimit = c.callLimit
	}
	callCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silent := fmt.Errorf("RPC endpoint sent nothing for %s: %w", silenceLimit, context.DeadlineExceeded)
	silence := time.AfterFunc(silenceLimit, func() { cancel(silent) })
	defer silence.Stop()
	slow := fmt.Errorf("RPC call took longer than %s: %w", callLimit, context.DeadlineExceeded)
	total := time.AfterFunc(callLimit, func() { cancel(slow) })
	defer total.Stop()

	status, header, body, err := postRPC(callCtx, rpcEndpoint, payload, func() { silence.Reset(silenceLimit) })
	if err != nil {
		if cause := context.Cause(callCtx); ctx.Err() == nil && cause != nil {
			return nil, cause
		}
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, newRPCStatusError(status, header, body)
	}
	return body, nil
}

func postRPC(ctx context.Context, rpcEndpoint string, payload []byte, received func()) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcEndpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(progressReader{source: resp.Body, received: received})
	return resp.StatusCode, resp.Header, body, err
}

// progressReader calls received each time source delivers data.
type progressReader struct {
	source   io.Reader
	received func()
}

func (r progressReader) Read(buffer []byte) (int, error) {
	n, err := r.source.Read(buffer)
	if n > 0 {
		r.received()
	}
	return n, err
}

// Call performs a JSON-RPC call against the network's configured endpoint
// (env var with the default-endpoint fallback). The result is decoded into
// `result` via JSON marshal/unmarshal — callers pass a pointer to a struct
// or string matching the method's return shape.
func (c *RPCClient) Call(ctx context.Context, network NetworkConfig, method string, params any, result any) error {
	rpcEndpoint := network.GetRPCEndpointWithDefault()
	if rpcEndpoint == "" {
		return fmt.Errorf("no RPC endpoint configured for network %s", network.Name)
	}
	return c.CallEndpoint(ctx, rpcEndpoint, method, params, result)
}

// CallEndpoint performs a JSON-RPC call against one explicit endpoint.
func (c *RPCClient) CallEndpoint(ctx context.Context, rpcEndpoint string, method string, params any, result any) error {
	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
		"id":      1,
	}

	reqJSON, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}

	body, err := c.post(ctx, rpcEndpoint, reqJSON)
	if err != nil {
		return err
	}

	var rpcResp struct {
		Result json.RawMessage  `json:"result"`
		Error  *json.RawMessage `json:"error"`
	}
	if unmarshalErr := json.Unmarshal(body, &rpcResp); unmarshalErr != nil {
		return unmarshalErr
	}

	if rpcResp.Error != nil {
		return newRPCResponseError("RPC error: "+string(*rpcResp.Error), *rpcResp.Error)
	}

	return decodeRPCResult(rpcResp.Result, result)
}

// BatchCall executes a bounded JSON-RPC batch in one HTTP request. EVM
// providers may return batch elements out of order, so every result is decoded
// by its request ID and a missing/duplicate response fails the whole batch.
func (c *RPCClient) BatchCall(ctx context.Context, network NetworkConfig, calls []RPCBatchCall) error {
	if len(calls) == 0 {
		return nil
	}
	rpcEndpoint := network.GetRPCEndpointWithDefault()
	if rpcEndpoint == "" {
		return fmt.Errorf("no RPC endpoint configured for network %s", network.Name)
	}
	return c.BatchCallEndpoint(ctx, rpcEndpoint, calls)
}

// BatchCallEndpoint executes a bounded JSON-RPC batch against one explicit
// endpoint, with the same response matching as BatchCall.
//
// How large an answer gets depends on the calls, so no batch size is safe in
// advance. When the endpoint refuses the batch for its size, the results it did
// send are kept and the other calls go out in smaller batches, down to one
// call; a call refused on its own fails the batch. Any other failure ends the
// batch at once: smaller batches would only add load.
func (c *RPCClient) BatchCallEndpoint(ctx context.Context, rpcEndpoint string, calls []RPCBatchCall) error {
	if len(calls) > 100 {
		return fmt.Errorf("RPC batch exceeds 100 calls")
	}
	for i, call := range calls {
		if call.Method == "" || call.Result == nil {
			return fmt.Errorf("RPC batch call %d has invalid method or result", i)
		}
	}
	size := len(calls)
	for len(calls) > 0 {
		count := min(size, len(calls))
		unanswered, err := c.batchOnce(ctx, rpcEndpoint, calls[:count])
		switch {
		case err == nil:
			calls = calls[count:]
		case isSizeRefusal(err) && count == 1 && calls[0].failed(err):
			calls = calls[1:]
		case !isSizeRefusal(err) || count == 1:
			return err
		case len(unanswered) < count:
			size = count - len(unanswered)
			calls = append(unanswered, calls[count:]...)
		default:
			size = count / 2
		}
	}
	return nil
}

// batchOnce sends the calls in one request and decodes every result it gets.
// With a size refusal it also returns the calls that got no result.
func (c *RPCClient) batchOnce(ctx context.Context, rpcEndpoint string, calls []RPCBatchCall) ([]RPCBatchCall, error) {
	requests := make([]map[string]any, len(calls))
	for i, call := range calls {
		requests[i] = map[string]any{
			"jsonrpc": "2.0", "method": call.Method, "params": call.Params, "id": i + 1,
		}
	}
	payload, err := json.Marshal(requests)
	if err != nil {
		return nil, err
	}
	body, err := c.post(ctx, rpcEndpoint, payload)
	if err != nil {
		return calls, err
	}
	type batchItem struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	failed := func(item batchItem) bool { return len(item.Error) > 0 && string(item.Error) != "null" }
	var responses []batchItem
	if err := json.Unmarshal(body, &responses); err != nil {
		// An endpoint that refuses the batch as a whole may answer with one object.
		var whole batchItem
		if json.Unmarshal(body, &whole) == nil && failed(whole) {
			return calls, newRPCResponseError("RPC batch error: "+string(whole.Error), whole.Error)
		}
		return nil, fmt.Errorf("decode RPC batch: %w", err)
	}
	seen := make([]bool, len(calls))
	answered := make([]bool, len(calls))
	var refusal error
	for _, item := range responses {
		index := item.ID - 1
		if failed(item) {
			failure := newRPCResponseError(fmt.Sprintf("RPC batch call %d error: %s", item.ID, string(item.Error)), item.Error)
			if !failure.sizeRefused() {
				if !failure.rateLimited() && index >= 0 && index < len(calls) && !seen[index] && calls[index].failed(failure) {
					seen[index], answered[index] = true, true
					continue
				}
				return nil, failure
			}
			refusal = failure
			if index >= 0 && index < len(calls) {
				seen[index] = true
			}
			continue
		}
		if index < 0 || index >= len(calls) || seen[index] {
			return nil, fmt.Errorf("RPC batch returned invalid or duplicate id %d", item.ID)
		}
		seen[index] = true
		if err := decodeRPCResult(item.Result, calls[index].Result); err != nil {
			return nil, fmt.Errorf("decode RPC batch call %d: %w", item.ID, err)
		}
		answered[index] = true
	}
	if refusal != nil {
		var unanswered []RPCBatchCall
		for i, ok := range answered {
			if !ok {
				unanswered = append(unanswered, calls[i])
			}
		}
		return unanswered, refusal
	}
	for i, ok := range seen {
		if !ok {
			return nil, fmt.Errorf("RPC batch response missing id %d", i+1)
		}
	}
	return nil, nil
}
