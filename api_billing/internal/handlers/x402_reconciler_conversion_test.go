package handlers

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
)

// afterChainID serves the Base Sepolia chain id and answers every other request
// with answer.
func afterChainID(answer func() (*http.Response, error)) testRoundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(body), "eth_chainId") {
			return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","id":1,"result":"0x14a34"}`), nil
		}
		return answer()
	}
}

func TestX402Reconciler_GetLatestBlockNumber_DecodeAndErrorHandling(t *testing.T) {
	appconfigtest.Set(t, "BASE_SEPOLIA_RPC_ENDPOINT", "https://rpc.test")
	network := NetworkConfig{
		Name:           "testnet",
		ChainID:        84532,
		RPCEndpointEnv: "BASE_SEPOLIA_RPC_ENDPOINT",
	}
	reconciler := &X402Reconciler{rpc: NewRPCClient()}

	t.Run("malformed json response", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{"result":`), nil
			}),
		})

		_, err := reconciler.getLatestBlockNumber(context.Background(), network)
		if err == nil {
			t.Fatal("expected unmarshal error")
		}
	})

	t.Run("rpc error payload", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"boom"}}`), nil
			}),
		})

		_, err := reconciler.getLatestBlockNumber(context.Background(), network)
		if err == nil || !strings.Contains(err.Error(), "RPC error:") || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("expected rpc error message, got %v", err)
		}
	})

	t.Run("successful decode", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","result":"0x2a"}`), nil
			}),
		})

		blockNumber, err := reconciler.getLatestBlockNumber(context.Background(), network)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if blockNumber != 42 {
			t.Fatalf("block number: got %d, want 42", blockNumber)
		}
	})
}

func TestX402Reconciler_GetTransactionReceipt_DecodeAndErrorHandling(t *testing.T) {
	appconfigtest.Set(t, "BASE_SEPOLIA_RPC_ENDPOINT", "https://rpc.test")
	network := NetworkConfig{
		Name:           "testnet",
		ChainID:        84532,
		RPCEndpointEnv: "BASE_SEPOLIA_RPC_ENDPOINT",
	}
	reconciler := &X402Reconciler{rpc: NewRPCClient()}

	t.Run("malformed json response", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{"result":`), nil
			}),
		})

		_, err := reconciler.getTransactionReceipt(context.Background(), network, "0xhash")
		if err == nil {
			t.Fatal("expected unmarshal error")
		}
	})

	t.Run("rpc error payload", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"denied"}}`), nil
			}),
		})

		_, err := reconciler.getTransactionReceipt(context.Background(), network, "0xhash")
		if err == nil || !strings.Contains(err.Error(), "RPC error:") || !strings.Contains(err.Error(), "denied") {
			t.Fatalf("expected rpc error message, got %v", err)
		}
	})

	t.Run("successful decode", func(t *testing.T) {
		withDefaultHTTPClient(t, &http.Client{
			Transport: afterChainID(func() (*http.Response, error) {
				return newJSONResponse(http.StatusOK, `{
					"jsonrpc":"2.0",
					"result":{"status":"0x1","blockNumber":"0x10","blockHash":"0x`+strings.Repeat("a", 64)+`","gasUsed":"0x5208"}
				}`), nil
			}),
		})

		receipt, err := reconciler.getTransactionReceipt(context.Background(), network, "0xhash")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if receipt == nil {
			t.Fatal("expected receipt")
		}
		if receipt.Status != "0x1" || receipt.BlockNumber != "0x10" || receipt.GasUsed != "0x5208" {
			t.Fatalf("unexpected receipt mapping: %+v", receipt)
		}
	})
}
