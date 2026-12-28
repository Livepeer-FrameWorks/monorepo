package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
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

	status, body, err := postRPC(callCtx, rpcEndpoint, payload, func() { silence.Reset(silenceLimit) })
	if err != nil {
		if cause := context.Cause(callCtx); ctx.Err() == nil && cause != nil {
			return nil, cause
		}
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("RPC HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func postRPC(ctx context.Context, rpcEndpoint string, payload []byte, received func()) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcEndpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(progressReader{source: resp.Body, received: received})
	return resp.StatusCode, body, err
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
		Result any              `json:"result"`
		Error  *json.RawMessage `json:"error"`
	}
	if unmarshalErr := json.Unmarshal(body, &rpcResp); unmarshalErr != nil {
		return unmarshalErr
	}

	if rpcResp.Error != nil {
		return fmt.Errorf("RPC error: %s", string(*rpcResp.Error))
	}

	resultJSON, err := json.Marshal(rpcResp.Result)
	if err != nil {
		return err
	}
	return json.Unmarshal(resultJSON, result)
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
func (c *RPCClient) BatchCallEndpoint(ctx context.Context, rpcEndpoint string, calls []RPCBatchCall) error {
	if len(calls) == 0 {
		return nil
	}
	if len(calls) > 100 {
		return fmt.Errorf("RPC batch exceeds 100 calls")
	}
	requests := make([]map[string]any, len(calls))
	for i, call := range calls {
		if call.Method == "" || call.Result == nil {
			return fmt.Errorf("RPC batch call %d has invalid method or result", i)
		}
		requests[i] = map[string]any{
			"jsonrpc": "2.0", "method": call.Method, "params": call.Params, "id": i + 1,
		}
	}
	payload, err := json.Marshal(requests)
	if err != nil {
		return err
	}
	body, err := c.post(ctx, rpcEndpoint, payload)
	if err != nil {
		return err
	}
	var responses []struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &responses); err != nil {
		return fmt.Errorf("decode RPC batch: %w", err)
	}
	seen := make([]bool, len(calls))
	for _, item := range responses {
		index := item.ID - 1
		if index < 0 || index >= len(calls) || seen[index] {
			return fmt.Errorf("RPC batch returned invalid or duplicate id %d", item.ID)
		}
		seen[index] = true
		if len(item.Error) > 0 && string(item.Error) != "null" {
			return fmt.Errorf("RPC batch call %d error: %s", item.ID, string(item.Error))
		}
		if len(item.Result) == 0 {
			return fmt.Errorf("RPC batch call %d omitted result", item.ID)
		}
		if err := json.Unmarshal(item.Result, calls[index].Result); err != nil {
			return fmt.Errorf("decode RPC batch call %d: %w", item.ID, err)
		}
	}
	for i, ok := range seen {
		if !ok {
			return fmt.Errorf("RPC batch response missing id %d", i+1)
		}
	}
	return nil
}
